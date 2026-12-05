//go:build linux

package vault

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// SecretServiceProtector stores the vault master key via secret-tool (libsecret).
type SecretServiceProtector struct{}

// DefaultProtector returns the Linux Secret Service key protector.
func DefaultProtector(string) KeyProtector {
	return &SecretServiceProtector{}
}

func (s *SecretServiceProtector) Label() string { return "Secret Service" }

func (s *SecretServiceProtector) Available(ctx context.Context) bool {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(cctx, "secret-tool", "lookup", "service", serviceName, "account", accountName)
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == ""
}

func (s *SecretServiceProtector) Save(ctx context.Context, masterKey []byte) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		cctx,
		"secret-tool",
		"store",
		"--label=Albiagent vault master key",
		"service", serviceName,
		"account", accountName,
	)
	cmd.Stdin = strings.NewReader(base64.StdEncoding.EncodeToString(masterKey))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("secret-tool store failed: %w", err)
	}
	return nil
}

func (s *SecretServiceProtector) Load(ctx context.Context) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(cctx, "secret-tool", "lookup", "service", serviceName, "account", accountName)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("secret-tool lookup failed: %w", err)
	}
	trimmed := strings.TrimSpace(stdout.String())
	if trimmed == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(trimmed)
}

func (s *SecretServiceProtector) Clear(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_ = exec.CommandContext(cctx, "secret-tool", "clear", "service", serviceName, "account", accountName).Run()
	return nil
}
