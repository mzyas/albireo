// Package fsutil provides cross-platform configuration path resolution, private
// directory creation, atomic file writes, HTML-unescaped JSON encoding, and memory scrubbing.
package fsutil

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// DefaultConfigDir returns the per-user Albiagent configuration directory, matching @albiagent/vault.
func DefaultConfigDir() string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("APPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Roaming")
		}
		return filepath.Join(base, "albiagent")
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "albiagent")
	default:
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" || !filepath.IsAbs(base) {
			base = filepath.Join(home, ".config")
		}
		return filepath.Join(base, "albiagent")
	}
}

// DefaultSessionsDir returns the default directory for saved conversations.
func DefaultSessionsDir(baseDir ...string) string {
	return filepath.Join(resolveBase(baseDir), "sessions")
}

// DefaultArtifactsDir returns the default directory for offloaded tool artifacts.
func DefaultArtifactsDir(baseDir ...string) string {
	return filepath.Join(resolveBase(baseDir), "artifacts")
}

// DefaultSkillsDir returns the default directory for user-level skills.
func DefaultSkillsDir(baseDir ...string) string {
	return filepath.Join(resolveBase(baseDir), "skills")
}

// DefaultMcpConfigFile returns the default path for user-level mcp.json.
func DefaultMcpConfigFile(baseDir ...string) string {
	return filepath.Join(resolveBase(baseDir), "mcp.json")
}

func resolveBase(baseDir []string) string {
	if len(baseDir) > 0 && baseDir[0] != "" {
		return baseDir[0]
	}
	return DefaultConfigDir()
}

// EnsurePrivateDir creates dir (including parents) with 0700 permissions on POSIX systems.
func EnsurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// WriteFileAtomic writes data to a private temp file in the same directory and renames it into place.
func WriteFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := EnsurePrivateDir(dir); err != nil {
		return err
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+filepath.Base(target)+"."+hex.EncodeToString(rnd[:])+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	written := 0
	for written < len(data) {
		n, werr := f.Write(data[written:])
		written += n
		if werr != nil {
			_ = f.Close()
			return werr
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := renameWithRetry(tmp, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func renameWithRetry(from, to string) error {
	for attempt := 0; ; attempt++ {
		err := os.Rename(from, to)
		if err == nil {
			return nil
		}
		if runtime.GOOS != "windows" || attempt >= 5 || !IsTransientErr(err) {
			return err
		}
		time.Sleep(time.Duration(50*(attempt+1)) * time.Millisecond)
	}
}

// ZeroBytes overwrites b with zero bytes.
func ZeroBytes(b []byte) {
	clear(b)
}

// MarshalJSONNoEscape encodes v as compact JSON without escaping '<', '>', or '&'.
func MarshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// MarshalJSONIndentNoEscape encodes v as pretty-printed JSON with custom prefix/indent,
// trailing LF newline, and no HTML escaping.
func MarshalJSONIndentNoEscape(v any, prefix, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(prefix, indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
