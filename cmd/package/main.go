// Command package wraps the native library in the archive expected by CPA's
// GitHub release installer. No configuration, mappings or headers are shipped.
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

func main() {
	bin := flag.String("bin", "bin", "directory containing the built library")
	out := flag.String("out", "bin/dist", "output directory")
	flag.Parse()
	version, err := os.ReadFile("VERSION")
	if err != nil {
		log.Fatal(err)
	}
	if err := pack(*bin, *out, strings.TrimSpace(string(version)), runtime.GOOS, runtime.GOARCH); err != nil {
		log.Fatal(err)
	}
}

func pack(bin, out, version, goos, arch string) error {
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(version) {
		return fmt.Errorf("expected a numeric major.minor.patch VERSION")
	}
	ext := map[string]string{"linux": "so", "darwin": "dylib", "windows": "dll"}[goos]
	if ext == "" {
		return fmt.Errorf("unsupported platform %q", goos)
	}
	library := "keyword-replacer." + ext
	raw, err := os.ReadFile(filepath.Join(bin, library))
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return fmt.Errorf("empty library %s", library)
	}
	name := fmt.Sprintf("keyword-replacer_%s_%s_%s.zip", version, goos, arch)
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	header := zip.FileHeader{Name: library, Method: zip.Deflate}
	header.SetModTime(time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC))
	header.SetMode(0755)
	entry, err := archive.CreateHeader(&header)
	if err != nil {
		return err
	}
	if _, err = entry.Write(raw); err != nil {
		return err
	}
	if err = archive.Close(); err != nil {
		return err
	}
	if err = os.MkdirAll(out, 0755); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(out, name), buf.Bytes(), 0644); err != nil {
		return err
	}
	sum := fmt.Sprintf("%x  %s\n", sha256.Sum256(buf.Bytes()), name)
	if err = os.WriteFile(filepath.Join(out, name+".sha256"), []byte(sum), 0644); err != nil {
		return err
	}
	fmt.Print(sum)
	return nil
}
