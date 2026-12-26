package updatepkg

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
)

func TestPackageVerifiesVersionTargetAndSigner(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var bundle, out bytes.Buffer
	payload := []byte("release test fixture")
	if err := Pack(&bundle, bytes.NewReader(payload), key, "v0.2.0", "linux", "arm64"); err != nil {
		t.Fatal(err)
	}
	check := func(key ed25519.PublicKey, version, target string) error {
		out.Reset()
		_, err := Verify(bytes.NewReader(bundle.Bytes()), int64(bundle.Len()), key, version, "linux", target, "v0.2.0", &out)
		return err
	}
	if err := check(pub, "v0.1.0", "arm64"); err != nil || !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("verify: %v", err)
	}
	if check(pub, "v0.2.0", "arm64") == nil || check(pub, "v0.1.0", "amd64") == nil || check(other, "v0.1.0", "arm64") == nil {
		t.Fatal("wrong version, platform or key accepted")
	}
}
