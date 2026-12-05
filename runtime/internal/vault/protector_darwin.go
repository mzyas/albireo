//go:build darwin

package vault

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const securityExe = "/usr/bin/security"

// MacKeychainProtector stores the vault master key in the macOS login Keychain via /usr/bin/security.
type MacKeychainProtector struct{}

// DefaultProtector returns the macOS Keychain key protector.
func DefaultProtector(string) KeyProtector {
	return &MacKeychainProtector{}
}

func (m *MacKeychainProtector) Label() string { return "macOS Keychain" }

func (m *MacKeychainProtector) Available(ctx context.Context) bool {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, securityExe, "default-keychain")
	return cmd.Run() == nil
}

func (m *MacKeychainProtector) Save(ctx context.Context, masterKey []byte) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -w %s\n",
		serviceName, accountName, serviceName, base64.StdEncoding.EncodeToString(masterKey))
	cmd := exec.CommandContext(cctx, securityExe, "-i")
	cmd.Stdin = strings.NewReader(line)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("security add-generic-password failed: %w", err)
	}
	return nil
}

func (m *MacKeychainProtector) Load(ctx context.Context) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var stdout bytes.Buffer
	cmd := exec.CommandContext(cctx, securityExe, "find-generic-password", "-s", serviceName, "-a", accountName, "-w")
	cmd.Stdout = &stdout
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
			return nil, nil
		}
		return nil, fmt.Errorf("security find-generic-password failed: %w", err)
	}
	trimmed := strings.TrimSpace(stdout.String())
	if trimmed == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(trimmed)
}

func (m *MacKeychainProtector) Clear(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_ = exec.CommandContext(cctx, securityExe, "delete-generic-password", "-s", serviceName, "-a", accountName).Run()
	return nil
}
