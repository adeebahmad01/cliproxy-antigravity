package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func main() {
	libraryPath := flag.String("library", "", "path to the compiled plugin library")
	archivePath := flag.String("archive", "", "path to the output zip archive")
	checksumPath := flag.String("checksum", "", "path to the output checksum file")
	noticesPath := flag.String("notices", "THIRD_PARTY_NOTICES.md", "path to THIRD_PARTY_NOTICES.md (optional unless explicitly specified)")
	flag.Parse()

	explicitNotices := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "notices" {
			explicitNotices = true
		}
	})

	if *libraryPath == "" || *archivePath == "" || *checksumPath == "" {
		fatalf("library, archive, and checksum are required")
	}

	archiveData, err := packageLibrary(*libraryPath, *archivePath, *noticesPath, explicitNotices)
	if err != nil {
		fatalf("package library error: %v", err)
	}

	checksum := sha256.Sum256(archiveData)
	line := fmt.Sprintf("%s  %s\n", hex.EncodeToString(checksum[:]), filepath.Base(*archivePath))
	if err := os.WriteFile(*checksumPath, []byte(line), 0o644); err != nil {
		fatalf("write checksum error: %v", err)
	}
}

func packageLibrary(libraryPath, archivePath, noticesPath string, requireNotices bool) ([]byte, error) {
	library, err := os.Open(libraryPath)
	if err != nil {
		return nil, fmt.Errorf("open library: %w", err)
	}
	defer library.Close()

	info, err := library.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat library: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		return nil, fmt.Errorf("create archive directory: %w", err)
	}

	archive, err := os.Create(archivePath)
	if err != nil {
		return nil, fmt.Errorf("create archive: %w", err)
	}

	writer := zip.NewWriter(archive)
	header, err := zip.FileInfoHeader(info)
	if err != nil {
		archive.Close()
		return nil, fmt.Errorf("create zip header: %w", err)
	}

	// Must be the basename at the root of the archive (e.g. cliproxy-antigravity.so)
	header.Name = filepath.Base(libraryPath)
	header.Method = zip.Deflate
	header.SetMode(0o755)

	entry, err := writer.CreateHeader(header)
	if err != nil {
		archive.Close()
		return nil, fmt.Errorf("create zip entry: %w", err)
	}

	if _, err := io.Copy(entry, library); err != nil {
		archive.Close()
		return nil, fmt.Errorf("copy library: %w", err)
	}

	if noticesPath != "" {
		if err := addNoticesToZip(writer, noticesPath, requireNotices); err != nil {
			archive.Close()
			return nil, err
		}
	}

	if err := writer.Close(); err != nil {
		archive.Close()
		return nil, fmt.Errorf("close zip writer: %w", err)
	}

	if err := archive.Close(); err != nil {
		return nil, fmt.Errorf("close archive: %w", err)
	}

	data, err := os.ReadFile(archivePath)
	if err != nil {
		return nil, fmt.Errorf("read archive: %w", err)
	}
	return data, nil
}

func addNoticesToZip(writer *zip.Writer, noticesPath string, required bool) error {
	notices, err := os.Open(noticesPath)
	if err != nil {
		if !required && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open notices: %w", err)
	}
	defer notices.Close()

	info, err := notices.Stat()
	if err != nil {
		return fmt.Errorf("stat notices: %w", err)
	}
	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return fmt.Errorf("create notices zip header: %w", err)
	}
	header.Name = "THIRD_PARTY_NOTICES.md"
	header.Method = zip.Deflate
	header.SetMode(0o644)

	entry, err := writer.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("create notices zip entry: %w", err)
	}
	if _, err := io.Copy(entry, notices); err != nil {
		return fmt.Errorf("copy notices: %w", err)
	}
	return nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
