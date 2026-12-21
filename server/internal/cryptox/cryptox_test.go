package cryptox

import (
	"strings"
	"testing"
)

const fixedKey = "IUIqPc6v3_vsUvsCi08pVl65fgJcwMNylQBTG4ofASI="

func TestFernetDecryptsPythonVectors(t *testing.T) {
	box, err := NewSecretBoxWithKey(fixedKey)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		cipher string
		want   string
	}{
		{
			name:   "host-key-seed",
			cipher: "enc::gAAAAABrKXBezCCWdtdyoNzwvjOSuihJGVFozeKrVBWAanZS5atihTJSNt9V4BOPDoiDG5UNSE6_4zKqeEb01DvrgvdE-meZPWIAiV4-WSFZWQcFMziu6GC4ePwl3_HHFxJl2rR2hGg4",
			want:   "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=",
		},
		{
			name:   "session-secret",
			cipher: "enc::gAAAAABrKW3AvybFUn4HQ0Eem4bi76Q3r7jbaJbObFL6LtdCLmf1SOd0ka9A2wxBOxyUhgOc-P4exFqLPSzhyeNq9MiIwyxUSPRHKGUMYk_4F2H4IbM1ErueHRuvZ2UpEUT0u-lnaTAD97psAXY-z5QW2UoOcNLd5OtC2QSTOBb4POoRgI3yaYw=",
			want:   "jubBsxgMhMIA8bLBRyg8RI9Ju4Fm9dLhPWYk0uu7-L-y-_SBYve5e8YJKkP1gxSJ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := box.Decrypt(tc.cipher)
			if err != nil {
				t.Fatalf("Decrypt: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Decrypt = %q, want %q", got, tc.want)
			}
		})
	}
	if got, err := box.Decrypt("plaintext"); err != nil || got != "plaintext" {
		t.Fatalf("plaintext passthrough = %q, %v", got, err)
	}
}

func TestFernetRoundTripAndTamperDetection(t *testing.T) {
	box, err := NewSecretBoxWithKey(fixedKey)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := box.Encrypt("hello 世界")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cipher, "enc::") {
		t.Fatalf("cipher missing enc:: prefix: %q", cipher)
	}
	plain, err := box.Decrypt(cipher)
	if err != nil || plain != "hello 世界" {
		t.Fatalf("roundtrip = %q, %v", plain, err)
	}
	tampered := cipher[:len(cipher)-2] + "AA"
	if _, err := box.Decrypt(tampered); err == nil {
		t.Fatal("tampered ciphertext was accepted")
	}
}

func TestArgon2VerifiesPythonHash(t *testing.T) {
	hash := "$argon2id$v=19$m=65536,t=3,p=4$OkRSoAExUWg6fYIqZ9Ax7g$G+lLfr2um3ETFW5AYIBu3qdoCJQh7XoNpUF/SH+Q2Hk"
	if !VerifyPassword("movieclaw-m0-pass", hash) {
		t.Fatal("valid password rejected")
	}
	if VerifyPassword("wrong-password", hash) {
		t.Fatal("wrong password accepted")
	}
	generated, err := HashPassword("another-secret")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(generated, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatalf("unexpected hash format: %s", generated)
	}
	if !VerifyPassword("another-secret", generated) || VerifyPassword("nope", generated) {
		t.Fatal("generated hash verification failed")
	}
}

func TestItsDangerousVectors(t *testing.T) {
	type adminPayload struct {
		U   string `json:"u"`
		Exp int64  `json:"exp"`
	}
	type accountsPayload struct {
		T []string `json:"t"`
	}
	cases := []struct {
		name   string
		salt   string
		obj    any
		expect string
	}{
		{
			name:   "admin",
			salt:   "movieclaw.session.v1",
			obj:    adminPayload{U: "admin", Exp: 123},
			expect: "eyJ1IjoiYWRtaW4iLCJleHAiOjEyM30.Rb6ASn9tRwripJ5VVxYniGDWpPw",
		},
		{
			name:   "accounts",
			salt:   "movieclaw.accounts.v1",
			obj:    accountsPayload{T: []string{"abc"}},
			expect: "eyJ0IjpbImFiYyJdfQ.QZAYV_b2PLpYyBs8eLsgQ6tGGFM",
		},
		{
			name:   "compressed-accounts",
			salt:   "movieclaw.accounts.v1",
			obj:    accountsPayload{T: []string{"mclaw_" + strings.Repeat("x", 43), "mclaw_" + strings.Repeat("y", 43), "mclaw_" + strings.Repeat("z", 43)}},
			expect: "",
		},
		{
			name:   "compressed-session",
			salt:   "movieclaw.session.v1",
			obj:    adminPayload{U: "admin", Exp: 123},
			expect: "eyJ1IjoiYWRtaW4iLCJleHAiOjEyM30.Rb6ASn9tRwripJ5VVxYniGDWpPw",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ser := NewURLSafeSerializer("secret", tc.salt)
			got, err := ser.Dumps(tc.obj)
			if err != nil {
				t.Fatal(err)
			}
			if tc.expect == "" {
				// Go flate output differs byte-wise from CPython zlib but is
				// valid zlib; Python accepts these tokens (verified by the
				// differential harness). Assert compression kicked in.
				if !strings.HasPrefix(got, ".") {
					t.Fatalf("expected compressed payload, got %q", got)
				}
			} else if got != tc.expect {
				t.Fatalf("Dumps = %q, want %q", got, tc.expect)
			}
			switch tc.obj.(type) {
			case adminPayload:
				var out map[string]any
				if err := ser.Loads(got, &out); err != nil {
					t.Fatalf("Loads: %v", err)
				}
				if out["u"] != "admin" {
					t.Fatalf("decoded payload = %#v", out)
				}
			case accountsPayload:
				var out map[string]any
				if err := ser.Loads(got, &out); err != nil {
					t.Fatalf("Loads: %v", err)
				}
				if _, ok := out["t"].([]any); !ok {
					t.Fatalf("decoded payload = %#v", out)
				}
			}
			if err := ser.Loads(got+"x", &map[string]any{}); err == nil {
				t.Fatal("tampered token accepted")
			}
		})
	}
	// Python's itsdangerous compressed payload (CPython zlib bytes).
	pySer := NewURLSafeSerializer("secret", "movieclaw.accounts.v1")
	var pyOut map[string]any
	pyToken := ".eJyrVipRsopWyk3OSSyPryAeKOlA9VQSD-B6qogHSrG1AKvzSBk.5M83zlX6x3QS8Us80XxWyU0M-6Y"
	if err := pySer.Loads(pyToken, &pyOut); err != nil {
		t.Fatalf("Loads Python compressed token: %v", err)
	}
	items, ok := pyOut["t"].([]any)
	if !ok || len(items) != 3 || items[0] != "mclaw_"+strings.Repeat("x", 43) {
		t.Fatalf("decoded Python token = %#v", pyOut)
	}
}
