package main

import (
	"archive/zip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPackageForStore(t *testing.T) {
	for system, ext := range map[string]string{"windows": "dll", "linux": "so", "darwin": "dylib"} {
		t.Run(system, func(t *testing.T) {
			dir := t.TempDir()
			library := "keyword-replacer." + ext
			if err := os.WriteFile(filepath.Join(dir, library), []byte("sample"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := pack(dir, dir, "0.8.0", system, "amd64"); err != nil {
				t.Fatal(err)
			}
			name := "keyword-replacer_0.8.0_" + system + "_amd64.zip"
			path := filepath.Join(dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := os.ReadFile(path + ".sha256")
			if err != nil || string(digest) != fmt.Sprintf("%x  %s\n", sha256.Sum256(raw), name) {
				t.Fatal("invalid checksum", err)
			}
			reader, err := zip.OpenReader(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			if len(reader.File) != 1 || reader.File[0].Name != library {
				t.Fatal("unexpected archive layout")
			}
			file, err := reader.File[0].Open()
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			got, err := io.ReadAll(file)
			if err != nil || string(got) != "sample" {
				t.Fatalf("invalid payload: %s %v", got, err)
			}
		})
	}
}
