package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeFileName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"report.pdf", "report.pdf"},
		{"../../etc/passwd", "passwd"},
		{`..\..\Windows\system.ini`, "system.ini"},
		{"..", "file"},
		{".", "file"},
		{"", "file"},
		{"   ", "file"},
		{"...", "file"},
		{"CON", "_CON"},
		{"con.txt", "_con.txt"},
		{"LPT1.tar.gz", "_LPT1.tar.gz"},
		{"nul", "_nul"},
		{"COM9.bin", "_COM9.bin"},
		{"console.txt", "console.txt"},
		{"bad<name>with:chars\"and|more?*.txt", "bad_name_with_chars_and_more__.txt"},
		{"trailing dots...", "trailing dots"},
		{"trailing spaces   ", "trailing spaces"},
		{"  leading", "leading"},
		{"nul\x00byte.txt", "nulbyte.txt"},
		{"line\nbreak.txt", "linebreak.txt"},
		{"bidi\u202egnp.exe", "bidignp.exe"},
		{"héllo wörld — 日本語.pdf", "héllo wörld — 日本語.pdf"},
		{"emoji 🚀 file.zip", "emoji 🚀 file.zip"},
		{".gitignore", ".gitignore"},
		{"archive.tar.gz", "archive.tar.gz"},
	}
	for _, c := range cases {
		got := SanitizeFileName(c.in)
		if got != c.want {
			t.Errorf("SanitizeFileName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := SanitizeFileName("a/b/../c"); got != "c" {
		t.Errorf("nested path = %q, want c", got)
	}
}

func TestSanitizeLongNames(t *testing.T) {
	long := strings.Repeat("é", 300) + ".pdf"
	got := SanitizeFileName(long)
	if !utf8.ValidString(got) {
		t.Fatal("sanitized name is not valid UTF-8")
	}
	if !strings.HasSuffix(got, ".pdf") {
		t.Fatalf("extension lost: %q", got[len(got)-10:])
	}
	if utf8.RuneCountInString(got) > maxSanitizedRunes || len(got) > maxSanitizedBytes {
		t.Fatalf("name too long: %d runes, %d bytes", utf8.RuneCountInString(got), len(got))
	}
	if strings.ContainsAny(got, "/\\") {
		t.Fatal("separator in sanitized name")
	}
	// Emoji are 4-byte runes: byte limit must still hold.
	emoji := strings.Repeat("😀", 200) + ".txt"
	got2 := SanitizeFileName(emoji)
	if len(got2) > maxSanitizedBytes || !strings.HasSuffix(got2, ".txt") {
		t.Fatalf("emoji name: %d bytes, suffix %q", len(got2), got2[len(got2)-4:])
	}
}

func TestValidateOfferName(t *testing.T) {
	good := []string{"report.pdf", "héllo.txt", "a b c.zip", ".gitignore", "x"}
	for _, n := range good {
		if err := ValidateOfferName(n); err != nil {
			t.Errorf("ValidateOfferName(%q) = %v, want nil", n, err)
		}
	}
	bad := []string{"", ".", "..", "a/b.txt", `a\b.txt`, "nul\x00.txt", "line\n.txt", strings.Repeat("a", 256), string([]byte{0xff, 0xfe})}
	for _, n := range bad {
		if err := ValidateOfferName(n); err == nil {
			t.Errorf("ValidateOfferName(%q) = nil, want error", n)
		}
	}
}

func TestCandidateName(t *testing.T) {
	if got := CandidateName("report.pdf", 0); got != "report.pdf" {
		t.Errorf("candidate 0 = %q", got)
	}
	if got := CandidateName("report.pdf", 1); got != "report (1).pdf" {
		t.Errorf("candidate 1 = %q", got)
	}
	if got := CandidateName("archive.tar.gz", 12); got != "archive.tar (12).gz" {
		t.Errorf("candidate 12 = %q", got)
	}
	if got := CandidateName("noext", 3); got != "noext (3)" {
		t.Errorf("noext candidate = %q", got)
	}
}

func TestFinalizePartNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	partDir := filepath.Join(dir, ".partial")
	if err := os.MkdirAll(partDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Existing files that must not be touched.
	for _, name := range []string{"report.pdf", "report (1).pdf"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("existing "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	part := filepath.Join(partDir, "abc.part")
	if err := os.WriteFile(part, []byte("new content"), 0o600); err != nil {
		t.Fatal(err)
	}
	finalName, finalPath, err := FinalizePart(part, dir, "report.pdf")
	if err != nil {
		t.Fatalf("FinalizePart: %v", err)
	}
	if finalName != "report (2).pdf" {
		t.Fatalf("final name = %q, want report (2).pdf", finalName)
	}
	got, _ := os.ReadFile(finalPath)
	if string(got) != "new content" {
		t.Fatalf("final content = %q", got)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("part file still exists: %v", err)
	}
	old, _ := os.ReadFile(filepath.Join(dir, "report.pdf"))
	if string(old) != "existing report.pdf" {
		t.Fatal("existing file was modified")
	}
	// A traversal-style name is sanitized by FinalizePart.
	part2 := filepath.Join(partDir, "def.part")
	_ = os.WriteFile(part2, []byte("x"), 0o600)
	name2, path2, err := FinalizePart(part2, dir, "../../escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	if name2 != "escape.txt" || filepath.Dir(path2) != dir {
		t.Fatalf("traversal not neutralized: %q %q", name2, path2)
	}
}

func TestAtomicWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "file.json")
	if err := AtomicWriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "hello" {
		t.Fatalf("read back: %q %v", got, err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestDocumentsDir(t *testing.T) {
	docs, err := DocumentsDir()
	if err != nil || docs == "" {
		t.Fatalf("DocumentsDir: %q %v", docs, err)
	}
	if !filepath.IsAbs(docs) {
		t.Fatalf("DocumentsDir not absolute: %q", docs)
	}
}
