//go:build windows

package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsDpapiRoundTripAndTSInterop(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dpapiFile := filepath.Join(dir, "master.dpapi")
	p := NewDpapiProtector(dpapiFile)

	if !p.Available(ctx) {
		t.Fatalf("expected Windows DPAPI to be available")
	}

	var master [32]byte
	if _, err := rand.Read(master[:]); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(ctx, master[:]); err != nil {
		t.Fatalf("DPAPI save failed: %v", err)
	}
	loaded, err := p.Load(ctx)
	if err != nil {
		t.Fatalf("DPAPI load failed: %v", err)
	}
	if !bytes.Equal(loaded, master[:]) {
		t.Fatalf("DPAPI round-trip mismatch")
	}

	// Bidirectional TS <-> Go DPAPI interop when node + built dist exist
	verifyScript := filepath.Join("..", "..", "scripts", "verify-interop.mjs")
	vaultDist := filepath.Join("..", "..", "..", "packages", "vault", "dist", "index.js")
	if _, err := os.Stat(vaultDist); err != nil {
		t.Skip("TS packages/vault/dist not built; skipping TS DPAPI interop check")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found; skipping TS DPAPI interop check")
	}

	masterB64 := base64.StdEncoding.EncodeToString(master[:])
	// 1. Go wrote master.dpapi -> TS DpapiProtector.load() verifies
	cmd := exec.Command("node", verifyScript, "--dpapi-file", dpapiFile, "--expected-b64", masterB64)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TS failed to unprotect Go DPAPI file: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "dpapi-load-ok") {
		t.Fatalf("unexpected output: %s", out)
	}

	// 2. TS writes ts.dpapi -> Go DpapiProtector.Load() verifies
	tsDpapiFile := filepath.Join(dir, "ts.dpapi")
	cmd2 := exec.Command("node", verifyScript, "--write-dpapi-file", tsDpapiFile, "--master-b64", masterB64)
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("TS failed to write DPAPI file: %v\n%s", err, out)
	}
	pTS := NewDpapiProtector(tsDpapiFile)
	loadedFromTS, err := pTS.Load(ctx)
	if err != nil {
		t.Fatalf("Go failed to unprotect TS DPAPI file: %v", err)
	}
	if !bytes.Equal(loadedFromTS, master[:]) {
		t.Fatalf("Go->TS DPAPI bytes mismatch")
	}

	if err := p.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	afterClear, err := p.Load(ctx)
	if err != nil || afterClear != nil {
		t.Fatalf("expected nil after Clear, got %v err=%v", afterClear, err)
	}
}
