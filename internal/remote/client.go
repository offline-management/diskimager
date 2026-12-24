// Package remote streams .dimg images to a dimgserver over HTTPS.
//
// The server uses a self-signed certificate. Clients pin its SHA-256
// fingerprint and authenticate with a shared key; both travel in the upload
// URL the server prints:
//
//	https://192.168.1.20:8443/?key=<key>&pin=<base64url sha256 of the certificate>
package remote

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	keyHeader = "Authorization"
	// SizeHeader carries the number of disk bytes the client plans to read;
	// informational only.
	SizeHeader = "X-Dimg-Planned-Bytes"
)

// Target is a parsed upload URL.
type Target struct {
	Base string // https://host:port
	Key  string
	Pin  []byte // SHA-256 of the server certificate (DER)
}

// IsURL reports whether s looks like an upload URL rather than a file path.
func IsURL(s string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(s)), "https://")
}

// ParseTarget parses an upload URL printed by dimgserver.
func ParseTarget(s string) (*Target, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("invalid upload URL: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("invalid upload URL: it must start with https:// and name a server")
	}
	q := u.Query()
	key, pin := q.Get("key"), q.Get("pin")
	if key == "" || pin == "" {
		return nil, errors.New("invalid upload URL: the key or pin is missing. Copy the whole URL printed by dimgserver")
	}
	p, err := base64.RawURLEncoding.DecodeString(pin)
	if err != nil || len(p) != sha256.Size {
		return nil, errors.New("invalid upload URL: bad certificate pin")
	}
	return &Target{Base: "https://" + u.Host, Key: key, Pin: p}, nil
}

// Host returns host:port, for display.
func (t *Target) Host() string { return strings.TrimPrefix(t.Base, "https://") }

// FormatURL builds the upload URL for a server.
func FormatURL(hostPort, key string, certDER []byte) string {
	sum := sha256.Sum256(certDER)
	return fmt.Sprintf("https://%s/?key=%s&pin=%s", hostPort, url.QueryEscape(key), base64.RawURLEncoding.EncodeToString(sum[:]))
}

func (t *Target) httpClient() *http.Client {
	tr := &http.Transport{
		Proxy:                 nil, // talk to the server directly
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 0,
		ForceAttemptHTTP2:     false,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// The certificate is self-signed; it is authenticated by its pinned
			// fingerprint instead of a CA.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("server sent no certificate")
				}
				sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
				if !hmac.Equal(sum[:], t.Pin) {
					return errors.New("the server's certificate does not match the pin in the upload URL")
				}
				return nil
			},
		},
	}
	return &http.Client{Transport: tr}
}

func (t *Target) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, t.Base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(keyHeader, "Bearer "+t.Key)
	return req, nil
}

type errorReply struct {
	Error string `json:"error"`
}

func replyError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e errorReply
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return fmt.Errorf("server: %s", e.Error)
	}
	return fmt.Errorf("server replied %s", resp.Status)
}

// PingInfo is the server's reply to Ping.
type PingInfo struct {
	Server    string `json:"server"`
	Version   string `json:"version"`
	FreeBytes int64  `json:"freeBytes"` // -1 if unknown
}

// Ping checks that the server is reachable, genuine and accepts the key.
func (t *Target) Ping(ctx context.Context) (*PingInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := t.newRequest(ctx, http.MethodGet, "/v1/ping", nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %w", t.Host(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, replyError(resp)
	}
	var pi PingInfo
	if err := json.NewDecoder(resp.Body).Decode(&pi); err != nil {
		return nil, fmt.Errorf("bad ping reply: %w", err)
	}
	return &pi, nil
}

// UploadResult is the server's reply to a completed upload.
type UploadResult struct {
	Name          string `json:"name"` // name the server stored the file under
	Size          int64  `json:"size"`
	Records       int64  `json:"records"`
	CapturedBytes int64  `json:"capturedBytes"`
}

// ImageSink streams an image to the server. The server verifies the image
// as it arrives; Commit succeeds only once the server has verified and
// stored it.
type ImageSink struct {
	pw     *io.PipeWriter
	done   chan struct{}
	res    *UploadResult
	err    error
	sent   int64
	cancel context.CancelFunc
	once   sync.Once
}

// NewImageSink starts uploading an image named name.
func (t *Target) NewImageSink(ctx context.Context, name string, plannedBytes int64) (*ImageSink, error) {
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	req, err := t.newRequest(ctx, http.MethodPut, "/v1/images/"+url.PathEscape(name), pr)
	if err != nil {
		cancel()
		return nil, err
	}
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(SizeHeader, fmt.Sprint(plannedBytes))
	s := &ImageSink{pw: pw, done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(s.done)
		resp, err := t.httpClient().Do(req)
		if err != nil {
			s.err = fmt.Errorf("upload to %s failed: %w", t.Host(), err)
			pr.CloseWithError(s.err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			s.err = replyError(resp)
			pr.CloseWithError(s.err)
			return
		}
		var r UploadResult
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			s.err = fmt.Errorf("bad upload reply: %w", err)
			return
		}
		s.res = &r
	}()
	return s, nil
}

func (s *ImageSink) Write(p []byte) (int, error) {
	n, err := s.pw.Write(p)
	s.sent += int64(n)
	if err != nil {
		// Report why the request ended, if it has.
		select {
		case <-s.done:
			if s.err != nil {
				return n, s.err
			}
		case <-time.After(5 * time.Second):
		}
	}
	return n, err
}

// Commit ends the upload and waits for the server to verify the image.
func (s *ImageSink) Commit() error {
	s.pw.Close()
	<-s.done
	if s.err != nil {
		return s.err
	}
	if s.res == nil {
		return errors.New("upload ended without a reply")
	}
	if s.res.Size != s.sent {
		return fmt.Errorf("server stored %d bytes, but %d were sent", s.res.Size, s.sent)
	}
	return nil
}

// Abort cancels the upload; the server discards what it received.
func (s *ImageSink) Abort() {
	s.once.Do(func() {
		s.pw.CloseWithError(errors.New("upload aborted"))
		s.cancel()
		<-s.done
	})
}

// Result returns the server's reply after a successful Commit.
func (s *ImageSink) Result() *UploadResult { return s.res }

// UploadLog stores a small text file (≤ 16 MiB) next to the images.
func (t *Target) UploadLog(ctx context.Context, name string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := t.newRequest(ctx, http.MethodPut, "/v1/logs/"+url.PathEscape(name), bytes.NewReader(data))
	if err != nil {
		return err
	}
	resp, err := t.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return replyError(resp)
	}
	return nil
}
