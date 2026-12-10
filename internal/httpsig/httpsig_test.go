package httpsig

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"testing"
)

// RFC 9421 附录 B.1.4 的 test-key-ed25519。
const rfcPrivateKeyPEM = `-----BEGIN PRIVATE KEY-----
MC4CAQAwBQYDK2VwBCIEIJ+DYvh6SEqVTm50DFtMDoQikTmiCqirVv9mWG9qfSnF
-----END PRIVATE KEY-----`

const rfcPublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAJrQLj5P/89iXES9+vFgrIy29clF9CC/oPPsw3c5D0bs=
-----END PUBLIC KEY-----`

func rfcKeys(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	block, _ := pem.Decode([]byte(rfcPrivateKeyPEM))
	priv, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	block, _ = pem.Decode([]byte(rfcPublicKeyPEM))
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return priv.(ed25519.PrivateKey), pub.(ed25519.PublicKey)
}

// rfcTestRequest 是 RFC 9421 附录 B.2 的 test-request。
func rfcTestRequest(t *testing.T) Message {
	t.Helper()
	u, err := url.Parse("https://example.com/foo?param=Value&Pet=dog")
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	h.Set("Date", "Tue, 20 Apr 2021 02:07:55 GMT")
	h.Set("Content-Type", "application/json")
	h.Set("Content-Digest", "sha-512=:WZDPaVn/7XgHaAy8pmojAkGWoRx2UFChF41A2svX+TaPm+AbwAgBWnrIiYllu7BNNyealdVLvRwEmTHWXvJwew==:")
	h.Set("Content-Length", "18")
	return Message{Method: http.MethodPost, TargetURI: u, Header: h}
}

// TestRFC9421B26Ed25519Vector 逐字节比对 RFC 9421 附录 B.2.6 的签名基、Signature-Input 与 Signature。
func TestRFC9421B26Ed25519Vector(t *testing.T) {
	priv, pub := rfcKeys(t)
	msg := rfcTestRequest(t)
	components := []string{"date", "@method", "@path", "@authority", "content-type", "content-length"}
	params := []Param{{Name: "created", Value: int64(1618884473)}, {Name: "keyid", Value: "test-key-ed25519"}}

	wantBase := "\"date\": Tue, 20 Apr 2021 02:07:55 GMT\n" +
		"\"@method\": POST\n" +
		"\"@path\": /foo\n" +
		"\"@authority\": example.com\n" +
		"\"content-type\": application/json\n" +
		"\"content-length\": 18\n" +
		"\"@signature-params\": (\"date\" \"@method\" \"@path\" \"@authority\" \"content-type\" \"content-length\");created=1618884473;keyid=\"test-key-ed25519\""
	base, err := SignatureBase(msg, components, params)
	if err != nil {
		t.Fatal(err)
	}
	if base != wantBase {
		t.Fatalf("signature base mismatch:\n got: %q\nwant: %q", base, wantBase)
	}

	sigInput, sig, err := Sign(msg, "sig-b26", components, params, priv)
	if err != nil {
		t.Fatal(err)
	}
	wantInput := `sig-b26=("date" "@method" "@path" "@authority" "content-type" "content-length");created=1618884473;keyid="test-key-ed25519"`
	wantSig := "sig-b26=:wqcAqbmYJ2ji2glfAMaRy4gruYYnx2nEFN2HN6jrnDnQCK1u02Gb04v9EDgwUPiu4A0w6vuQv5lIp5WPpBKRCw==:"
	if sigInput != wantInput {
		t.Fatalf("Signature-Input = %s\nwant %s", sigInput, wantInput)
	}
	if sig != wantSig {
		t.Fatalf("Signature = %s\nwant %s", sig, wantSig)
	}

	parsed, err := Parse(sigInput, sig)
	if err != nil || len(parsed) != 1 {
		t.Fatalf("Parse = %+v, %v", parsed, err)
	}
	if err := VerifyEd25519(msg, parsed[0], pub); err != nil {
		t.Fatalf("verify RFC vector: %v", err)
	}
	if created, ok := parsed[0].Int("created"); !ok || created != 1618884473 {
		t.Fatalf("created param = %d %v", created, ok)
	}
	if keyid, ok := parsed[0].String("keyid"); !ok || keyid != "test-key-ed25519" {
		t.Fatalf("keyid param = %q %v", keyid, ok)
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	priv, pub := rfcKeys(t)
	msg := rfcTestRequest(t)
	components := []string{"@method", "@target-uri", "content-digest"}
	params := []Param{
		{Name: "created", Value: int64(1796911430)},
		{Name: "expires", Value: int64(1796911730)},
		{Name: "nonce", Value: "dGhpcy1pcy1hLTE2LWJ5dGUtbm9uY2U"},
		{Name: "keyid", Value: "site-a.example#ed25519-2026-12"},
		{Name: "alg", Value: "ed25519"},
	}
	input, sig, err := Sign(msg, "sig1", components, params, priv)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(input, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyEd25519(msg, parsed[0], pub); err != nil {
		t.Fatalf("untampered request rejected: %v", err)
	}

	tampered := []func(m *Message){
		func(m *Message) { m.Method = http.MethodGet },
		func(m *Message) { m.TargetURI, _ = url.Parse("https://example.com/foo?param=Value&Pet=cat") },
		func(m *Message) { m.TargetURI, _ = url.Parse("http://example.com/foo?param=Value&Pet=dog") },
		func(m *Message) { m.Header.Set("Content-Digest", ContentDigest([]byte("other"))) },
	}
	for i, mutate := range tampered {
		m := rfcTestRequest(t)
		mutate(&m)
		if err := VerifyEd25519(m, parsed[0], pub); !errors.Is(err, ErrVerify) {
			t.Errorf("tamper %d: err = %v, want ErrVerify", i, err)
		}
	}

	// 改动签名参数（如延长 expires）同样使签名失效。
	forged := parsed[0]
	forged.Params = append([]Param(nil), forged.Params...)
	forged.Params[1] = Param{Name: "expires", Value: int64(1999999999)}
	if err := VerifyEd25519(msg, forged, pub); !errors.Is(err, ErrVerify) {
		t.Fatalf("forged params: err = %v", err)
	}
	m := rfcTestRequest(t)
	m.Header.Del("Content-Digest")
	if err := VerifyEd25519(m, parsed[0], pub); !errors.Is(err, ErrVerify) {
		t.Fatalf("missing covered field: err = %v", err)
	}
}

func TestContentDigest(t *testing.T) {
	// docs/protocol/v1.md 示例：{"hello": "world"}（不含换行）的 sha-256 摘要。
	if got := ContentDigest([]byte(`{"hello": "world"}`)); got != "sha-256=:X48E9qOokqqrvdts8nOJRJN3OWDUoyWxBf7kbu9DBPE=:" {
		t.Fatalf("ContentDigest = %s", got)
	}
	// RFC 9530 附录 B.1：带结尾换行的同一正文。
	if got := ContentDigest([]byte("{\"hello\": \"world\"}\n")); got != "sha-256=:RK/0qy18MlBSVnWgjwz6lZEWjP/lF5HF9bvEF8FabDg=:" {
		t.Fatalf("ContentDigest with LF = %s", got)
	}
	// 协议规定无正文请求同样发送空串摘要。
	if got := ContentDigest(nil); got != "sha-256=:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=:" {
		t.Fatalf("empty ContentDigest = %s", got)
	}

	body := []byte(`{"a":1}`)
	if err := VerifyContentDigest(ContentDigest(body), body); err != nil {
		t.Fatal(err)
	}
	if err := VerifyContentDigest("sha-512=:AAAA:, "+ContentDigest(body), body); err != nil {
		t.Fatalf("multi-algorithm digest: %v", err)
	}
	if err := VerifyContentDigest(ContentDigest(body), []byte(`{"a":2}`)); !errors.Is(err, ErrVerify) {
		t.Fatalf("mismatch err = %v", err)
	}
	if err := VerifyContentDigest("sha-512=:AAAA:", body); !errors.Is(err, ErrVerify) {
		t.Fatalf("missing sha-256 err = %v", err)
	}
	if err := VerifyContentDigest("sha-256=:not base64!:", body); !errors.Is(err, ErrMalformed) {
		t.Fatalf("bad base64 err = %v", err)
	}
}

func TestParseRejectsMalformedHeaders(t *testing.T) {
	good := `sig1=("@method" "@target-uri");created=1;keyid="k"`
	sig := "sig1=:AAAA:"
	bad := []struct{ input, sig string }{
		{`sig1=("@method""@target-uri");created=1`, sig},
		{`sig1=("@method";sf "@target-uri");created=1`, sig},
		{`sig1=("@method");created=1;created=2`, sig},
		{`sig1=("@method");created=1.5`, sig},
		{`sig1=("@method");created=?1`, sig},
		{`sig1=("@method"`, sig},
		{`Sig1=("@method")`, sig},
		{good, `sig2=:AAAA:`},
		{good, `sig1=("x")`},
		{good + ",", sig},
		{`sig1=("@method"), sig1=("@path")`, sig},
	}
	for _, tc := range bad {
		if _, err := Parse(tc.input, tc.sig); err == nil {
			t.Errorf("Parse(%q, %q) accepted malformed input", tc.input, tc.sig)
		}
	}
	if _, err := Parse(good, sig); err != nil {
		t.Fatalf("Parse(good) = %v", err)
	}
	multi, err := Parse(`sig1=("@method");created=1, sig2=("@path");keyid="x\"y"`, "sig1=:AAAA:, sig2=:BBBB:")
	if err != nil || len(multi) != 2 {
		t.Fatalf("multi-signature parse = %+v %v", multi, err)
	}
	if v, _ := multi[1].String("keyid"); v != `x"y` {
		t.Fatalf("escaped keyid = %q", v)
	}
}

func TestDerivedComponents(t *testing.T) {
	u, _ := url.Parse("https://Example.COM:443/a%20b?x=1")
	m := Message{Method: "post", TargetURI: u, Header: http.Header{}}
	want := map[string]string{
		"@method":     "POST",
		"@authority":  "example.com",
		"@scheme":     "https",
		"@path":       "/a%20b",
		"@query":      "?x=1",
		"@target-uri": "https://Example.COM:443/a%20b?x=1",
	}
	for name, v := range want {
		got, err := componentValue(m, name)
		if err != nil || got != v {
			t.Errorf("%s = %q, %v; want %q", name, got, err, v)
		}
	}
	u2, _ := url.Parse("http://127.0.0.1:8448/x")
	if got, _ := componentValue(Message{TargetURI: u2}, "@authority"); got != "127.0.0.1:8448" {
		t.Errorf("authority with port = %q", got)
	}
	if _, err := componentValue(m, "@request-response"); err == nil {
		t.Error("unsupported derived component accepted")
	}
	if _, err := componentValue(m, "Content-Type"); err == nil {
		t.Error("uppercase field component accepted")
	}
}
