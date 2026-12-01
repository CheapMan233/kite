package registry

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

// writeTar 用给定的条目写一个 tar（gzip=true 时额外压缩）。
func writeTar(t *testing.T, path string, entries map[string]string, gzipped bool) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var w *tar.Writer
	var gz *gzip.Writer
	if gzipped {
		gz = gzip.NewWriter(f)
		w = tar.NewWriter(gz)
	} else {
		w = tar.NewWriter(f)
	}
	for name, body := range entries {
		if err := w.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCollectImageTarsDirectImage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "image.tar")
	writeTar(t, p, map[string]string{
		"manifest.json": `[{"Config":"c.json","RepoTags":["pess/auth:V1"]}]`,
		"c.json":        `{}`,
	}, false)

	got, err := collectImageTars(p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0] != p {
		t.Fatalf("want the original file, got %v", got)
	}
}

func TestCollectImageTarsPatchPackage(t *testing.T) {
	dir := t.TempDir()
	// 先造一个内层镜像 tar（带 manifest.json）
	inner := filepath.Join(dir, "inner.tar")
	writeTar(t, inner, map[string]string{
		"manifest.json": `[{"Config":"c.json","RepoTags":["pess/auth:V1"]}]`,
	}, false)
	innerBody, err := os.ReadFile(inner)
	if err != nil {
		t.Fatal(err)
	}

	// 再造补丁包：pkg/images/image.tar + pkg/file/xxx
	pkg := filepath.Join(dir, "pkg.tar.gz")
	writeTar(t, pkg, map[string]string{
		"zhoutaojian-x-patch/VERSION":                  "1.0.0",
		"zhoutaojian-x-patch/images/image.tar":         string(innerBody),
		"zhoutaojian-x-patch/file/docker-compose.yaml": "services: {}",
	}, true)

	got, err := collectImageTars(pkg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 extracted tar, got %d (%v)", len(got), got)
	}
	defer os.Remove(got[0])
	if got[0] == pkg {
		t.Fatal("should extract nested image.tar, not return the package itself")
	}
	// 解出来的应该还是合法 tar
	f, err := os.Open(got[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := tar.NewReader(f).Next(); err != nil {
		t.Fatalf("extracted file is not a tar: %v", err)
	}
}

func TestCollectImageTarsRejectsUnknown(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "random.tar.gz")
	writeTar(t, p, map[string]string{
		"foo/bar.txt": "hello",
	}, true)

	if _, err := collectImageTars(p); err == nil {
		t.Fatal("want error for archive without manifest.json and without images/*.tar")
	} else if _, ok := err.(*importError); !ok {
		t.Fatalf("want importError with user-facing message, got %T", err)
	}
}
