// Package pcname picks a Windows computer name for a PC that a backup was
// restored onto: "PC-" and its BIOS serial number, or a random one when
// the firmware has no usable serial.
package pcname

import (
	"crypto/rand"
	"strings"
)

// MaxLen is the longest computer (NetBIOS) name Windows accepts.
const MaxLen = 15

const prefix = "PC-"

// Firmware ships serial numbers like these when none was set: words found
// anywhere in one, and whole values.
var (
	placeholderWords = []string{"o.e.m", "oem", "default", "serial", "to be filled", "system", "chassis", "invalid", "unknown", "not specified", "not applicable"}
	placeholderExact = []string{"none", "n/a", "na", "0123456789", "123456789", "1234567890", "12345678"}
)

// FromSerial returns "PC-" and the serial number's letters and digits (its
// last 12, to fit 15 characters), or "" when serial is empty or a
// placeholder.
func FromSerial(serial string) string {
	low := strings.ToLower(strings.TrimSpace(serial))
	if low == "" {
		return ""
	}
	for _, p := range placeholderWords {
		if strings.Contains(low, p) {
			return ""
		}
	}
	for _, p := range placeholderExact {
		if low == p {
			return ""
		}
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(serial) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) < 4 || strings.Count(s, s[:1]) == len(s) { // too short, or 00000000 / FFFFFFFF
		return ""
	}
	if n := MaxLen - len(prefix); len(s) > n {
		s = s[len(s)-n:]
	}
	return prefix + s
}

// Random returns "PC-" and 8 random letters and digits.
func Random() string {
	const set = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no look-alikes
	b := make([]byte, 8)
	rand.Read(b)
	for i := range b {
		b[i] = set[int(b[i])%len(set)]
	}
	return prefix + string(b)
}

// For returns the name for a PC with this BIOS serial number.
func For(serial string) string {
	if n := FromSerial(serial); n != "" {
		return n
	}
	return Random()
}
