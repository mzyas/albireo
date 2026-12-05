package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/scrypt"
)

const (
	VaultVersion = 1
	ScryptN      = 32768
	ScryptR      = 8
	ScryptP      = 1
	HKDFInfo     = "albiagent-vault-v1"
	KeyLen       = 32
	SaltLen      = 16
	IVLen        = 12
	TagLen       = 16
)

// Protection identifies how the vault's encryption key is protected.
type Protection string

const (
	ProtectionOSKeychain Protection = "os-keychain"
	ProtectionPassphrase Protection = "passphrase"
	ProtectionUnknown    Protection = "unknown"
)

// ScryptParams holds fixed scrypt parameters for passphrase mode.
type ScryptParams struct {
	N int `json:"N"`
	R int `json:"r"`
	P int `json:"p"`
}

// KdfParams describes the key derivation header stored in vault.enc.json.
type KdfParams struct {
	Mode   Protection    `json:"mode"`
	Salt   string        `json:"salt"`
	Scrypt *ScryptParams `json:"scrypt,omitempty"`
}

// VaultEnvelope is the on-disk JSON envelope of vault.enc.json.
type VaultEnvelope struct {
	Version    int       `json:"version"`
	Kdf        KdfParams `json:"kdf"`
	IV         string    `json:"iv"`
	Tag        string    `json:"tag"`
	Ciphertext string    `json:"ciphertext"`
}

// NewKdf creates a new KdfParams with a fresh random 16-byte salt.
func NewKdf(mode Protection) (KdfParams, error) {
	var salt [SaltLen]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return KdfParams{}, err
	}
	encoded := base64.StdEncoding.EncodeToString(salt[:])
	if mode == ProtectionPassphrase {
		return KdfParams{
			Mode:   mode,
			Salt:   encoded,
			Scrypt: &ScryptParams{N: ScryptN, R: ScryptR, P: ScryptP},
		}, nil
	}
	return KdfParams{Mode: mode, Salt: encoded}, nil
}

// DeriveFromMasterKey derives the 32-byte vault key from the OS-stored master key using HKDF-SHA256.
func DeriveFromMasterKey(masterKey []byte, kdf KdfParams) ([]byte, error) {
	if len(masterKey) != KeyLen {
		return nil, NewError(ErrBadKey, "The stored master key has the wrong length.")
	}
	salt, err := decodeBase64Exact(kdf.Salt)
	if err != nil || len(salt) != SaltLen {
		return nil, NewError(ErrCorrupt, "The vault file has an invalid kdf header.")
	}
	r := hkdf.New(sha256.New, masterKey, salt, []byte(HKDFInfo))
	key := make([]byte, KeyLen)
	if _, err := io.ReadFull(r, key); err != nil {
		fsutil.ZeroBytes(key)
		return nil, err
	}
	return key, nil
}

// DeriveFromPassphrase derives the 32-byte vault key from a user passphrase using scrypt.
func DeriveFromPassphrase(passphrase string, kdf KdfParams) ([]byte, error) {
	if kdf.Mode != ProtectionPassphrase || kdf.Scrypt == nil {
		return nil, NewError(ErrInvalid, "This vault is not protected by a passphrase.")
	}
	salt, err := decodeBase64Exact(kdf.Salt)
	if err != nil || len(salt) != SaltLen {
		return nil, NewError(ErrCorrupt, "The vault file has an invalid kdf header.")
	}
	return scrypt.Key([]byte(passphrase), salt, kdf.Scrypt.N, kdf.Scrypt.R, kdf.Scrypt.P, KeyLen)
}

type aadEnvelope struct {
	Version int `json:"version"`
	Kdf     any `json:"kdf"`
}

type aadKdfKeychain struct {
	Mode Protection `json:"mode"`
	Salt string     `json:"salt"`
}

type aadKdfPassphrase struct {
	Mode   Protection   `json:"mode"`
	Salt   string       `json:"salt"`
	Scrypt ScryptParams `json:"scrypt"`
}

// canonicalAAD produces exact key-ordered JSON bytes matching TS crypto.ts `aad(version, kdf)`.
func canonicalAAD(version int, kdf KdfParams) ([]byte, error) {
	var canonical any
	if kdf.Mode == ProtectionPassphrase {
		if kdf.Scrypt == nil {
			return nil, NewError(ErrCorrupt, "The vault file has an invalid kdf header.")
		}
		canonical = aadKdfPassphrase{
			Mode: kdf.Mode,
			Salt: kdf.Salt,
			Scrypt: ScryptParams{
				N: kdf.Scrypt.N,
				R: kdf.Scrypt.R,
				P: kdf.Scrypt.P,
			},
		}
	} else {
		canonical = aadKdfKeychain{
			Mode: kdf.Mode,
			Salt: kdf.Salt,
		}
	}
	return fsutil.MarshalJSONNoEscape(aadEnvelope{
		Version: version,
		Kdf:     canonical,
	})
}

// Seal encrypts plaintext with AES-256-GCM under a fresh random 12-byte IV and canonical AAD.
func Seal(key []byte, kdf KdfParams, plaintext []byte) (VaultEnvelope, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return VaultEnvelope{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return VaultEnvelope{}, err
	}
	var iv [IVLen]byte
	if _, err := rand.Read(iv[:]); err != nil {
		return VaultEnvelope{}, err
	}
	aad, err := canonicalAAD(VaultVersion, kdf)
	if err != nil {
		return VaultEnvelope{}, err
	}
	sealed := gcm.Seal(nil, iv[:], plaintext, aad)
	ctLen := len(sealed) - TagLen
	return VaultEnvelope{
		Version:    VaultVersion,
		Kdf:        kdf,
		IV:         base64.StdEncoding.EncodeToString(iv[:]),
		Tag:        base64.StdEncoding.EncodeToString(sealed[ctLen:]),
		Ciphertext: base64.StdEncoding.EncodeToString(sealed[:ctLen]),
	}, nil
}

// Unseal authenticates AAD and decrypts an envelope's ciphertext.
func Unseal(key []byte, env VaultEnvelope) ([]byte, error) {
	fail := func() error {
		return NewError(ErrBadKey, "Could not decrypt the vault: wrong passphrase or key, or the file was modified.")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fail()
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fail()
	}
	iv, err := decodeBase64Exact(env.IV)
	if err != nil || len(iv) != IVLen {
		return nil, fail()
	}
	tag, err := decodeBase64Exact(env.Tag)
	if err != nil || len(tag) != TagLen {
		return nil, fail()
	}
	ct, err := decodeBase64Exact(env.Ciphertext)
	if err != nil {
		return nil, fail()
	}
	aad, err := canonicalAAD(env.Version, env.Kdf)
	if err != nil {
		return nil, fail()
	}
	combined := make([]byte, len(ct)+len(tag))
	copy(combined, ct)
	copy(combined[len(ct):], tag)
	plaintext, err := gcm.Open(nil, iv, combined, aad)
	fsutil.ZeroBytes(combined)
	if err != nil {
		return nil, fail()
	}
	return plaintext, nil
}

// ParseEnvelope strictly validates vault.enc.json before any KDF runs on its parameters.
func ParseEnvelope(data []byte) (VaultEnvelope, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file is not valid JSON.")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file is not valid JSON.")
	}
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file is malformed.")
	}

	verNum, hasVer := asStrictInt(obj["version"])
	if !hasVer || verNum != VaultVersion {
		return VaultEnvelope{}, NewError(ErrCorrupt, fmt.Sprintf("Unsupported vault version: %v.", obj["version"]))
	}

	kdfObj, ok := obj["kdf"].(map[string]any)
	if !ok || kdfObj == nil {
		return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file has an invalid kdf header.")
	}
	saltStr, ok := kdfObj["salt"].(string)
	if !ok || !isBase64Len(saltStr, SaltLen) {
		return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file has an invalid kdf header.")
	}
	modeStr, _ := kdfObj["mode"].(string)

	var parsedKdf KdfParams
	switch Protection(modeStr) {
	case ProtectionOSKeychain:
		parsedKdf = KdfParams{Mode: ProtectionOSKeychain, Salt: saltStr}
	case ProtectionPassphrase:
		scryptObj, ok := kdfObj["scrypt"].(map[string]any)
		if !ok || scryptObj == nil {
			return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file has unsupported scrypt parameters.")
		}
		n, okN := asStrictInt(scryptObj["N"])
		r, okR := asStrictInt(scryptObj["r"])
		p, okP := asStrictInt(scryptObj["p"])
		if !okN || !okR || !okP || n != ScryptN || r != ScryptR || p != ScryptP {
			return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file has unsupported scrypt parameters.")
		}
		parsedKdf = KdfParams{
			Mode:   ProtectionPassphrase,
			Salt:   saltStr,
			Scrypt: &ScryptParams{N: n, R: r, P: p},
		}
	default:
		return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file has an unknown protection mode.")
	}

	ivStr, okIV := obj["iv"].(string)
	tagStr, okTag := obj["tag"].(string)
	ctStr, okCT := obj["ciphertext"].(string)
	if !okIV || !okTag || !okCT || !isBase64Len(ivStr, IVLen) || !isBase64Len(tagStr, TagLen) || !isValidBase64(ctStr) {
		return VaultEnvelope{}, NewError(ErrCorrupt, "The vault file has a malformed payload.")
	}

	return VaultEnvelope{
		Version:    VaultVersion,
		Kdf:        parsedKdf,
		IV:         ivStr,
		Tag:        tagStr,
		Ciphertext: ctStr,
	}, nil
}

func isValidBase64(s string) bool {
	if strings.ContainsAny(s, "\r\n \t") {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(s)
	return err == nil
}

func isBase64Len(s string, expectedBytes int) bool {
	if !isValidBase64(s) {
		return false
	}
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == expectedBytes
}

func decodeBase64Exact(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n \t") {
		return nil, NewError(ErrCorrupt, "invalid base64")
	}
	return base64.StdEncoding.DecodeString(s)
}

func asStrictInt(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		return 0, false
	}
	i, err := num.Int64()
	if err != nil {
		return 0, false
	}
	return int(i), true
}
