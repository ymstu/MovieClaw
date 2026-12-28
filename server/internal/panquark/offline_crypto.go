package panquark

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"fmt"
)

// Quark's offline (BT/magnet) endpoints expect the JSON request body masked
// with the web client's "wg" scheme. Only the production secureNo is needed.
const (
	offlineWGDefaultSecureNo = 14100
	offlineWGKey             = "e21247a68938d36f"
)

func wgEncrypt(plain []byte) (string, error) {
	block, err := aes.NewCipher([]byte(offlineWGKey))
	if err != nil {
		return "", fmt.Errorf("quark: wg key: %w", err)
	}
	padded := pkcs7Pad(plain, block.BlockSize())
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(offlineWGKey)).CryptBlocks(encrypted, padded)
	var buffer bytes.Buffer
	var prefix [2]byte
	binary.BigEndian.PutUint16(prefix[:], uint16(offlineWGDefaultSecureNo))
	buffer.Write(prefix[:])
	buffer.Write(encrypted)
	return base64.StdEncoding.EncodeToString(buffer.Bytes()), nil
}

func wgDecrypt(cipherB64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil {
		return nil, fmt.Errorf("quark: wg response base64: %w", err)
	}
	if len(raw) < 2+aes.BlockSize {
		return nil, fmt.Errorf("quark: wg response too short")
	}
	secureNo := int(binary.BigEndian.Uint16(raw[:2]))
	if secureNo != offlineWGDefaultSecureNo {
		return nil, fmt.Errorf("quark: unsupported wg secure number %d", secureNo)
	}
	block, err := aes.NewCipher([]byte(offlineWGKey))
	if err != nil {
		return nil, fmt.Errorf("quark: wg key: %w", err)
	}
	body := raw[2:]
	if len(body)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("quark: wg response is not block aligned")
	}
	plain := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, []byte(offlineWGKey)).CryptBlocks(plain, body)
	return pkcs7Unpad(plain, block.BlockSize())
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	return append(append([]byte(nil), data...), bytes.Repeat([]byte{byte(pad)}, pad)...)
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, fmt.Errorf("quark: wg plaintext is not block aligned")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, fmt.Errorf("quark: wg plaintext padding is invalid")
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, fmt.Errorf("quark: wg plaintext padding is invalid")
		}
	}
	return data[:len(data)-pad], nil
}
