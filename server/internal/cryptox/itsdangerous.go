package cryptox

import (
	"bytes"
	"compress/zlib"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// URLSafeSerializer mirrors itsdangerous.URLSafeSerializer with the default
// django-concat key derivation and HMAC-SHA1 signature.
type URLSafeSerializer struct {
	secret string
	salt   string
}

// NewURLSafeSerializer creates a serializer isolated by salt.
func NewURLSafeSerializer(secret, salt string) *URLSafeSerializer {
	return &URLSafeSerializer{secret: secret, salt: salt}
}

// SignPayload signs an already encoded payload (base64 JSON or "."+compressed).
func (s *URLSafeSerializer) SignPayload(payload string) string {
	key := s.deriveKey()
	mac := hmac.New(sha1.New, key)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

func (s *URLSafeSerializer) deriveKey() []byte {
	h := sha1.New()
	h.Write([]byte(s.salt))
	h.Write([]byte("signer"))
	h.Write([]byte(s.secret))
	return h.Sum(nil)
}

// Dumps serializes obj (in Go struct field order) and signs it.
func (s *URLSafeSerializer) Dumps(obj any) (string, error) {
	raw, err := marshalCompactJSON(obj)
	if err != nil {
		return "", err
	}
	payload := encodePayload(raw)
	return s.SignPayload(payload), nil
}

// Loads verifies the signature and decodes the payload into out.
func (s *URLSafeSerializer) Loads(token string, out any) error {
	dot := strings.LastIndex(token, ".")
	if dot <= 0 || dot == len(token)-1 {
		return errors.New("bad signature")
	}
	payload, sig := token[:dot], token[dot+1:]
	key := s.deriveKey()
	mac := hmac.New(sha1.New, key)
	mac.Write([]byte(payload))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return errors.New("bad signature")
	}
	raw, err := decodePayload(payload)
	if err != nil {
		return fmt.Errorf("bad payload: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("bad payload: %w", err)
	}
	return nil
}

func encodePayload(raw []byte) string {
	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	if compressed.Len() < len(raw)-1 {
		return "." + base64.RawURLEncoding.EncodeToString(compressed.Bytes())
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodePayload(payload string) ([]byte, error) {
	decompress := strings.HasPrefix(payload, ".")
	if decompress {
		payload = payload[1:]
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, err
	}
	if !decompress {
		return raw, nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	return io.ReadAll(zr)
}

func marshalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
