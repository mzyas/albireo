package fsutil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteFileAtomicAndDirs(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "sub", "test.json")
	if err := WriteFileAtomic(target, []byte("{\"ok\":1}\n")); err != nil {
		t.Fatalf("first WriteFileAtomic failed: %v", err)
	}
	if err := WriteFileAtomic(target, []byte("{\"ok\":2}\n")); err != nil {
		t.Fatalf("overwrite WriteFileAtomic failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if string(got) != "{\"ok\":2}\n" {
		t.Fatalf("unexpected file contents: %q", string(got))
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatalf("readdir failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "test.json" {
		t.Fatalf("expected no leftover tmp files, got %v", entries)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 file perm, got %o", st.Mode().Perm())
		}
		dst, err := os.Stat(filepath.Dir(target))
		if err != nil {
			t.Fatal(err)
		}
		if dst.Mode().Perm() != 0o700 {
			t.Fatalf("expected 0700 dir perm, got %o", dst.Mode().Perm())
		}
	}
}

func TestZeroBytesAndJSONNoEscape(t *testing.T) {
	secret := []byte("super-secret")
	ZeroBytes(secret)
	for i, b := range secret {
		if b != 0 {
			t.Fatalf("byte %d not zeroed", i)
		}
	}

	raw, err := MarshalJSONNoEscape(map[string]string{"url": "https://a.test/?a=1&b=<2>"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `\u0026`) || strings.Contains(string(raw), `\u003c`) {
		t.Fatalf("unexpected HTML escaping in %s", string(raw))
	}
}

func TestDefaultDirs(t *testing.T) {
	dir := DefaultConfigDir()
	if filepath.Base(dir) != "albiagent" {
		t.Fatalf("expected albiagent suffix, got %s", dir)
	}
	if DefaultSessionsDir("/tmp/custom") != filepath.Join("/tmp/custom", "sessions") {
		t.Fatalf("unexpected sessions dir")
	}
	if DefaultArtifactsDir("/tmp/custom") != filepath.Join("/tmp/custom", "artifacts") {
		t.Fatalf("unexpected artifacts dir")
	}
}
