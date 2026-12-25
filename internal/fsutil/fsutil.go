// Package fsutil provides safe cross-platform file naming, atomic file
// writes, atomic finalization of received files, and the platform Documents
// directory.
package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxNameBytes is the maximum byte length of a file name offered by a peer.
	MaxNameBytes = 255
	// maxSanitizedRunes keeps final names comfortably below filesystem limits
	// on macOS (255 UTF-8 bytes), Windows (260-char legacy paths) and Linux.
	maxSanitizedRunes = 140
	maxSanitizedBytes = 180
	maxExtRunes       = 16
)

// reservedWindowsNames are device names that cannot be used as file names on
// Windows, with or without an extension.
var reservedWindowsNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// ValidateOfferName checks a file name received from a peer. It rejects
// anything that is not a plain, non-empty, single path component. Receivers
// still sanitize names with SanitizeFileName before touching the filesystem.
func ValidateOfferName(name string) error {
	if name == "" {
		return errors.New("file name is empty")
	}
	if len(name) > MaxNameBytes {
		return fmt.Errorf("file name is too long (%d bytes)", len(name))
	}
	if !utf8.ValidString(name) {
		return errors.New("file name is not valid UTF-8")
	}
	if name == "." || name == ".." {
		return errors.New("file name is a path component")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("file name contains control characters")
		}
		if r == '/' || r == '\\' {
			return errors.New("file name contains path separators")
		}
	}
	return nil
}

// SanitizeFileName converts an untrusted file name into a safe single path
// component that is valid on macOS, Windows, and Linux. It never returns an
// empty string and never returns a path separator, "..", or a Windows reserved
// device name.
func SanitizeFileName(name string) string {
	// Defensively strip any directory components first.
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	// Normalize invalid UTF-8 and drop invisible bidi/format controls that
	// could disguise an extension.
	name = strings.ToValidUTF8(name, "_")
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case r >= 0x200e && r <= 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0xfeff:
			continue
		case r == '<' || r == '>' || r == ':' || r == '"' || r == '/' || r == '\\' || r == '|' || r == '?' || r == '*':
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimRight(b.String(), " .")
	out = strings.TrimLeft(out, " ")
	if out == "" || out == "." || out == ".." {
		return "file"
	}
	// Reserve a leading underscore for Windows device names ("CON", "NUL.txt", ...).
	base := out
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	if reservedWindowsNames[strings.ToUpper(strings.TrimSpace(base))] {
		out = "_" + out
	}
	out = truncateName(out, maxSanitizedRunes, maxSanitizedBytes)
	out = strings.TrimRight(out, " .")
	if out == "" {
		return "file"
	}
	return out
}

// splitName splits a name into stem and extension, treating very long
// "extensions" as part of the stem so truncation keeps meaningful text.
func splitName(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	if utf8.RuneCountInString(ext) > maxExtRunes || ext == name {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}

func truncateName(name string, maxRunes, maxBytes int) string {
	if utf8.RuneCountInString(name) <= maxRunes && len(name) <= maxBytes {
		return name
	}
	stem, ext := splitName(name)
	extRunes := utf8.RuneCountInString(ext)
	extBytes := len(ext)
	if extRunes > maxExtRunes {
		ext, stem = "", name
		extRunes, extBytes = 0, 0
	}
	stemBudgetRunes := maxRunes - extRunes
	stemBudgetBytes := maxBytes - extBytes
	if stemBudgetRunes < 1 {
		stemBudgetRunes = 1
	}
	if stemBudgetBytes < 4 {
		stemBudgetBytes = 4
	}
	var b strings.Builder
	runes, bytes := 0, 0
	for _, r := range stem {
		if runes+1 > stemBudgetRunes || bytes+utf8.RuneLen(r) > stemBudgetBytes {
			break
		}
		b.WriteRune(r)
		runes++
		bytes += utf8.RuneLen(r)
	}
	trimmed := strings.TrimRight(b.String(), " .")
	if trimmed == "" {
		trimmed = "file"
	}
	return trimmed + ext
}

// CandidateName returns the i-th conflict-free name for name:
// "report.pdf", "report (1).pdf", "report (2).pdf", ...
func CandidateName(name string, i int) string {
	if i <= 0 {
		return name
	}
	stem, ext := splitName(name)
	suffix := fmt.Sprintf(" (%d)", i)
	budgetRunes := maxSanitizedRunes - utf8.RuneCountInString(suffix)
	budgetBytes := maxSanitizedBytes - len(suffix)
	if budgetRunes < 1 {
		budgetRunes = 1
	}
	if budgetBytes < 4 {
		budgetBytes = 4
	}
	var b strings.Builder
	runes, bytes := 0, 0
	for _, r := range stem {
		if runes+1 > budgetRunes || bytes+utf8.RuneLen(r) > budgetBytes {
			break
		}
		b.WriteRune(r)
		runes++
		bytes += utf8.RuneLen(r)
	}
	return b.String() + suffix + ext
}

// FinalizePart atomically moves a completed partial file into dir using the
// first available name derived from name. It never overwrites an existing
// file; on conflict it appends " (1)", " (2)", ... before the extension.
// partPath must live on the same filesystem as dir.
func FinalizePart(partPath, dir, name string) (finalName, finalPath string, err error) {
	base := SanitizeFileName(name)
	for i := 0; i < 10000; i++ {
		cand := CandidateName(base, i)
		dest := filepath.Join(dir, cand)
		moved, cerr := claimAndMove(partPath, dest)
		if cerr != nil {
			return "", "", cerr
		}
		if moved {
			return cand, dest, nil
		}
	}
	return "", "", fmt.Errorf("no free file name available for %q", base)
}

// AtomicWriteFile writes data to path via a temporary file in the same
// directory, fsyncs it, and renames it into place.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	tmpName = ""
	return nil
}

// HasControlRunes reports whether s contains control characters.
func HasControlRunes(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
