package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUpgradeVerifiesChecksumsBeforeDownloadingArchive(t *testing.T) {
	oldVer := version
	version = "1.0.0"
	defer func() { version = oldVer }()

	assetName := archiveName("9.9.9", runtime.GOOS, runtime.GOARCH)
	var archiveHits atomic.Int32

	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"tag_name":"v9.9.9","assets":[`+
			`{"name":%q,"browser_download_url":%q},`+
			`{"name":"checksums.txt","browser_download_url":%q}]}`,
			assetName, base+"/files/"+assetName, base+"/files/checksums.txt")
	})
	mux.HandleFunc("/files/"+assetName, func(w http.ResponseWriter, r *http.Request) {
		archiveHits.Add(1)
		_, _ = w.Write([]byte("should-not-be-fetched"))
	})
	mux.HandleFunc("/files/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  other_asset.tar.gz\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base = srv.URL

	exe := filepath.Join(t.TempDir(), "bodek")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Missing Sigstore bundle must fail BEFORE fetching the archive.
	var out bytes.Buffer
	if err := upgrade(context.Background(), srv.Client(), srv.URL+"/latest", exe, upgradeOptions{}, &out); err == nil {
		t.Fatal("expected failure without signature bundle")
	}
	if archiveHits.Load() != 0 {
		t.Fatalf("archive downloaded %d times before signature verification", archiveHits.Load())
	}

	// Even with --skip-signature, missing asset entry in checksums.txt must fail BEFORE fetching archive.
	if err := upgrade(context.Background(), srv.Client(), srv.URL+"/latest", exe, upgradeOptions{skipSignature: true}, &out); err == nil {
		t.Fatal("expected failure when asset missing from checksums.txt")
	}
	if archiveHits.Load() != 0 {
		t.Fatalf("archive downloaded %d times when missing from checksums.txt", archiveHits.Load())
	}
}

func TestExtractRejectsOversizedBinary(t *testing.T) {
	oldMax := maxExtractBytes
	maxExtractBytes = 1024
	defer func() { maxExtractBytes = oldMax }()

	big := bytes.Repeat([]byte("A"), 2048)

	tgz := buildTarGz(t, "bodek", big)
	if _, err := extractTarGz(tgz); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("extractTarGz allowed oversized binary: err = %v", err)
	}

	zp := buildZip(t, "bodek.exe", big)
	if _, err := extractZip(zp); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("extractZip allowed oversized binary: err = %v", err)
	}

	// Decoy file larger than the outer gzip decompression cap before `bodek` must fail.
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	decoy := bytes.Repeat([]byte{0}, (1<<20)+4096)
	_ = tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: int64(len(decoy)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(decoy)
	_ = tw.WriteHeader(&tar.Header{Name: "bodek", Mode: 0o755, Size: 3, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("ok!"))
	_ = tw.Close()
	_ = gz.Close()
	if _, err := extractTarGz(buf.Bytes()); err == nil {
		t.Error("extractTarGz decompressed oversized decoy entry past outer gzip cap")
	}
}
