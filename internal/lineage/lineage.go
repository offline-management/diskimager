// Package lineage remembers, on the PC, the last image the portal accepted
// and its manifest, so the next backup can be an incremental on it.
package lineage

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"offline.management/diskimager/internal/dimg"
	"offline.management/diskimager/internal/uploadapi"
)

// Store keeps the record in Dir.
type Store struct{ Dir string }

// Last is the most recent verified image of this PC.
type Last struct {
	UploadID string `json:"uploadId"`
	SHA256   string `json:"sha256"`
	Manifest dimg.Manifest
}

func (s Store) jsonPath() string     { return filepath.Join(s.Dir, "last-backup.json") }
func (s Store) manifestPath() string { return filepath.Join(s.Dir, "last-backup.manifest") }

// Load returns the last image, or nil if there is none usable.
// Forget drops the record of the last backup, so the next one is full.
func (s Store) Forget() {
	os.Remove(s.jsonPath())
	os.Remove(s.manifestPath())
}

func (s Store) Load() *Last {
	b, err := os.ReadFile(s.jsonPath())
	if err != nil {
		return nil
	}
	var l Last
	if json.Unmarshal(b, &l) != nil || l.UploadID == "" || len(l.SHA256) != 64 {
		return nil
	}
	if l.Manifest, err = dimg.ReadManifestFile(s.manifestPath()); err != nil {
		return nil
	}
	return &l
}

// Save records a verified image as the base for the next backup.
func (s Store) Save(uploadID string, sha []byte, m dimg.Manifest) error {
	if uploadID == "" || len(sha) != 32 {
		return errors.New("lineage: incomplete image record")
	}
	os.Remove(s.jsonPath()) // never pair a new manifest with an old record
	if err := dimg.WriteManifestFile(s.manifestPath(), m); err != nil {
		return err
	}
	js, _ := json.Marshal(Last{UploadID: uploadID, SHA256: hex.EncodeToString(sha)})
	tmp := s.jsonPath() + ".tmp"
	if err := os.WriteFile(tmp, js, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.jsonPath())
}

// Plan is the outcome of asking the portal for an incremental.
type Plan struct {
	Lineage dimg.Lineage  // goes into the image metadata
	Prev    dimg.Manifest // pieces to leave out; nil for a full image
	// Base: the index of the organization's base image; blocks it holds
	// are stored as references (Lineage.Base names the image).
	Base *dimg.BaseIndex
}

// Request fills in the parent fields of a create request (none if full is
// asked for or there is no usable last image).
func Request(req *uploadapi.CreateRequest, last *Last, full bool) {
	if last != nil && !full {
		req.Parent, req.ParentSHA256 = last.UploadID, last.SHA256
	}
}

// Decide turns the portal's answer into what to capture.
func Decide(resp *uploadapi.CreateResponse, last *Last) Plan {
	if resp.Incremental && last != nil && resp.Parent == last.UploadID {
		return Plan{
			Lineage: dimg.Lineage{Kind: dimg.KindIncremental, Parent: &dimg.Parent{ID: last.UploadID, SHA256: last.SHA256}},
			Prev:    last.Manifest,
		}
	}
	return Plan{Lineage: dimg.Lineage{Kind: dimg.KindFull}}
}
