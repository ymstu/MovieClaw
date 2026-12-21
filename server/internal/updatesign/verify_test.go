package updatesign

import "testing"

// Vector produced by CPython cryptography:
// Ed25519PrivateKey.from_private_bytes(bytes(range(32))).sign(msg)
func TestVerifyPythonSignatureVector(t *testing.T) {
	const pub = "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	const sig = "bPYwPRGEBwpNBLleluqN9VXF660fAhFlq+8WAQYHzVLW5o3lKGc/vXCalLGP8EqySDXZjX8GDnVn0xkEu+w7Dg=="
	msg := []byte(`{"version":"0.54.0","requires_runtime":1}`)
	if err := Verify(msg, []byte(sig+"\n"), pub); err != nil {
		t.Fatalf("valid Python vector rejected: %v", err)
	}
	if err := Verify([]byte(`{"version":"0.54.1","requires_runtime":1}`), []byte(sig), pub); err == nil {
		t.Fatal("tampered message accepted")
	}
	if err := Verify(msg, []byte(sig[:len(sig)-4]+"AAAA"), pub); err == nil {
		t.Fatal("tampered signature accepted")
	}
	if err := Verify(msg, []byte("not-base64"), pub); err == nil {
		t.Fatal("invalid signature encoding accepted")
	}
	if err := Verify(msg, []byte(sig), "short"); err == nil {
		t.Fatal("invalid public key accepted")
	}
}
