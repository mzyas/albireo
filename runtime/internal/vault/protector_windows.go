//go:build windows

package vault

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"golang.org/x/sys/windows"
)

const cryptProtectUIForbidden = 0x1

var (
	crypt32              = windows.NewLazySystemDLL("crypt32.dll")
	procCryptProtectData = crypt32.NewProc("CryptProtectData")
	procCryptUnprotect   = crypt32.NewProc("CryptUnprotectData")
)

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func newDataBlob(b []byte) dataBlob {
	if len(b) == 0 {
		return dataBlob{}
	}
	return dataBlob{
		cbData: uint32(len(b)),
		pbData: &b[0],
	}
}

// DpapiProtector stores the vault master key in <dir>/master.dpapi protected by Win32 DPAPI (CurrentUser).
type DpapiProtector struct {
	File string

	probeOnce sync.Once
	probeOK   bool
}

// NewDpapiProtector creates a DpapiProtector storing the wrapped key at file.
func NewDpapiProtector(file string) *DpapiProtector {
	return &DpapiProtector{File: file}
}

// DefaultProtector returns the Windows DPAPI key protector for dir.
func DefaultProtector(dir string) KeyProtector {
	return NewDpapiProtector(filepath.Join(dir, "master.dpapi"))
}

func (p *DpapiProtector) Label() string { return "Windows DPAPI" }

func (p *DpapiProtector) Available(context.Context) bool {
	p.probeOnce.Do(func() {
		out, err := dpapiProtect([]byte{0})
		if err == nil {
			fsutil.ZeroBytes(out)
			p.probeOK = true
		}
	})
	return p.probeOK
}

func (p *DpapiProtector) Save(_ context.Context, masterKey []byte) error {
	wrapped, err := dpapiProtect(masterKey)
	if err != nil {
		return err
	}
	defer fsutil.ZeroBytes(wrapped)
	line := base64.StdEncoding.EncodeToString(wrapped) + "\n"
	return fsutil.WriteFileAtomic(p.File, []byte(line))
}

func (p *DpapiProtector) Load(context.Context) ([]byte, error) {
	raw, err := os.ReadFile(p.File)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	wrapped, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("DPAPI decode failed: %w", err)
	}
	return dpapiUnprotect(wrapped)
}

func (p *DpapiProtector) Clear(context.Context) error {
	err := os.Remove(p.File)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func dpapiProtect(data []byte) ([]byte, error) {
	entropy := []byte(dpapiEntropy)
	inBlob := newDataBlob(data)
	entropyBlob := newDataBlob(entropy)
	var outBlob dataBlob

	r1, _, callErr := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(&inBlob)),
		0,
		uintptr(unsafe.Pointer(&entropyBlob)),
		0,
		0,
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&outBlob)),
	)
	if r1 == 0 {
		return nil, fmt.Errorf("DPAPI Protect failed: %w", callErr)
	}
	defer func() {
		if outBlob.pbData != nil {
			// Zero native buffer before freeing
			buf := unsafe.Slice(outBlob.pbData, outBlob.cbData)
			fsutil.ZeroBytes(buf)
			_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.pbData)))
		}
	}()
	out := make([]byte, outBlob.cbData)
	copy(out, unsafe.Slice(outBlob.pbData, outBlob.cbData))
	return out, nil
}

func dpapiUnprotect(wrapped []byte) ([]byte, error) {
	entropy := []byte(dpapiEntropy)
	inBlob := newDataBlob(wrapped)
	entropyBlob := newDataBlob(entropy)
	var outBlob dataBlob

	r1, _, callErr := procCryptUnprotect.Call(
		uintptr(unsafe.Pointer(&inBlob)),
		0,
		uintptr(unsafe.Pointer(&entropyBlob)),
		0,
		0,
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&outBlob)),
	)
	if r1 == 0 {
		return nil, fmt.Errorf("DPAPI Unprotect failed: %w", callErr)
	}
	defer func() {
		if outBlob.pbData != nil {
			buf := unsafe.Slice(outBlob.pbData, outBlob.cbData)
			fsutil.ZeroBytes(buf)
			_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.pbData)))
		}
	}()
	out := make([]byte, outBlob.cbData)
	copy(out, unsafe.Slice(outBlob.pbData, outBlob.cbData))
	return out, nil
}
