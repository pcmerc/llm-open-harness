package main

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSkillArchive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "notes")
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	for name, body := range map[string]string{"SKILL.md": "---\nname: notes\n---\n", "references/a.md": "a", ".env": "TOKEN=x"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "leak.txt")); err != nil {
		t.Skip("symlinks not supported:", err)
	}
	data, err := skillArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	slices.Sort(names)
	if want := []string{"notes/SKILL.md", "notes/references/a.md"}; !slices.Equal(names, want) {
		t.Fatalf("archive has %v, want %v (no hidden files or symlinks)", names, want)
	}
	if _, err := skillArchive(filepath.Join(dir, "references")); err == nil {
		t.Fatal("a folder without SKILL.md was archived")
	}
}
