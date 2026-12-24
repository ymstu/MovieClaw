// Package cryptox implements wire-compatible crypto primitives used by MovieClaw:
// Fernet ("enc::" prefix), Argon2id password hashes and itsdangerous URL-safe
// signed cookies.
package cryptox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	encPrefix = "enc::"
)

// Fernet implements the Fernet spec with a 32-byte urlsafe-base64 key.
type Fernet struct {
	key []byte
}

// NewFernet creates a Fernet instance from a 32-byte raw key.
func NewFernet(key []byte) (*Fernet, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("fernet key must be 32 bytes, got %d", len(key))
	}
	cp := append([]byte(nil), key...)
	return &Fernet{key: cp}, nil
}

// ParseFernetKey decodes a urlsafe base64 Fernet key.
func ParseFernetKey(encoded string) ([]byte, error) {
	encoded = strings.TrimSpace(encoded)
	raw, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, fmt.Errorf("decode fernet key: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("fernet key must be 32 bytes, got %d", len(raw))
	}
	return raw, nil
}

// GenerateFernetKey returns a urlsafe base64 key with padding, like
// cryptography.fernet.Fernet.generate_key().
func GenerateFernetKey() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(raw), nil
}

// Encrypt encrypts plaintext and returns a Fernet token.
func (f *Fernet) Encrypt(plaintext []byte) (string, error) {
	return f.encryptAt(plaintext, time.Now())
}

func (f *Fernet) encryptAt(plaintext []byte, now time.Time) (string, error) {
	block, err := aes.NewCipher(f.key[16:32])
	if err != nil {
		return "", err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	out := make([]byte, 0, 1+8+16+len(ciphertext)+32)
	out = append(out, 0x80)
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(now.Unix()))
	out = append(out, ts[:]...)
	out = append(out, iv...)
	out = append(out, ciphertext...)
	mac := hmac.New(sha256.New, f.key[:16])
	mac.Write(out)
	out = append(out, mac.Sum(nil)...)
	return base64.URLEncoding.EncodeToString(out), nil
}

// Decrypt decrypts a Fernet token.
func (f *Fernet) Decrypt(token string) ([]byte, error) {
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(token)
	}
	if err != nil {
		return nil, fmt.Errorf("decode fernet token: %w", err)
	}
	if len(raw) < 1+8+aes.BlockSize+aes.BlockSize+32 {
		return nil, errors.New("fernet token too short")
	}
	if raw[0] != 0x80 {
		return nil, errors.New("invalid fernet version")
	}
	body, sig := raw[:len(raw)-32], raw[len(raw)-32:]
	mac := hmac.New(sha256.New, f.key[:16])
	mac.Write(body)
	expected := mac.Sum(nil)
	if subtle.ConstantTimeCompare(sig, expected) != 1 {
		return nil, errors.New("fernet hmac verification failed")
	}
	iv := body[9:25]
	ciphertext := body[25:]
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid fernet ciphertext length")
	}
	block, err := aes.NewCipher(f.key[16:32])
	if err != nil {
		return nil, err
	}
	padded := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(padded, ciphertext)
	return pkcs7Unpad(padded, aes.BlockSize)
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padding")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, errors.New("invalid padding")
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, errors.New("invalid padding")
		}
	}
	return data[:len(data)-pad], nil
}

// SecretBox mirrors movieclaw_db.crypto.SecretBox: values stored in
// app_setting carry the "enc::" prefix and legacy plaintext passes through.
type SecretBox struct {
	fernet *Fernet
}

// OpenSecretBox resolves the Fernet key from MASTER_KEY (SHA-256 derived) or
// from the key file, generating a 0600 key file on first use.
func OpenSecretBox(masterKey, keyFile string) (*SecretBox, error) {
	var raw []byte
	if masterKey != "" {
		sum := sha256.Sum256([]byte(masterKey))
		raw = sum[:]
	} else {
		if keyFile == "" {
			return nil, errors.New("secret key file path is empty")
		}
		data, err := os.ReadFile(keyFile)
		if err == nil {
			decoded, err := ParseFernetKey(string(data))
			if err != nil {
				return nil, fmt.Errorf("load secret key file %s: %w", keyFile, err)
			}
			raw = decoded
		} else if os.IsNotExist(err) {
			encoded, err := GenerateFernetKey()
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Dir(keyFile), 0o755); err != nil {
				return nil, err
			}
			// Create exclusively (write a 0600 temp file, then hard-link it into
			// place) so a concurrent starter or a pre-existing/symlinked path is
			// never truncated and readers never observe a partial key.
			tmp, err := os.CreateTemp(filepath.Dir(keyFile), ".secret_key-*")
			if err != nil {
				return nil, err
			}
			tmpPath := tmp.Name()
			_ = tmp.Chmod(0o600)
			if _, err := tmp.WriteString(encoded); err != nil {
				_ = tmp.Close()
				_ = os.Remove(tmpPath)
				return nil, err
			}
			if err := tmp.Close(); err != nil {
				_ = os.Remove(tmpPath)
				return nil, err
			}
			if err := os.Link(tmpPath, keyFile); err != nil {
				_ = os.Remove(tmpPath)
				if os.IsExist(err) {
					data, readErr := os.ReadFile(keyFile)
					if readErr != nil {
						return nil, fmt.Errorf("load secret key file %s: %w", keyFile, readErr)
					}
					decoded, parseErr := ParseFernetKey(string(data))
					if parseErr != nil {
						return nil, fmt.Errorf("load secret key file %s: %w", keyFile, parseErr)
					}
					raw = decoded
				} else {
					return nil, err
				}
			} else {
				_ = os.Remove(tmpPath)
				decoded, err := ParseFernetKey(encoded)
				if err != nil {
					return nil, err
				}
				raw = decoded
			}
		} else {
			return nil, fmt.Errorf("read secret key file %s: %w", keyFile, err)
		}
	}
	fernet, err := NewFernet(raw)
	if err != nil {
		return nil, err
	}
	return &SecretBox{fernet: fernet}, nil
}

// NewSecretBoxWithKey builds a SecretBox from a urlsafe-base64 Fernet key.
func NewSecretBoxWithKey(encodedKey string) (*SecretBox, error) {
	raw, err := ParseFernetKey(encodedKey)
	if err != nil {
		return nil, err
	}
	fernet, err := NewFernet(raw)
	if err != nil {
		return nil, err
	}
	return &SecretBox{fernet: fernet}, nil
}

// Encrypt encrypts plaintext and adds the "enc::" prefix.
func (s *SecretBox) Encrypt(plaintext string) (string, error) {
	token, err := s.fernet.Encrypt([]byte(plaintext))
	if err != nil {
		return "", err
	}
	return encPrefix + token, nil
}

// Decrypt decrypts "enc::" values; values without the prefix pass through.
func (s *SecretBox) Decrypt(value string) (string, error) {
	if !strings.HasPrefix(value, encPrefix) {
		return value, nil
	}
	token := strings.TrimPrefix(value, encPrefix)
	raw, err := s.fernet.Decrypt(token)
	if err != nil {
		return "", fmt.Errorf("配置密文解密失败：加密密钥可能已变更或密钥文件丢失，无法还原该敏感字段: %w", err)
	}
	return string(raw), nil
}

// IsEncrypted reports whether value carries the enc:: prefix.
func IsEncrypted(value string) bool {
	return strings.HasPrefix(value, encPrefix)
}
