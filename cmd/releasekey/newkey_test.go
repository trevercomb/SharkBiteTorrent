package main

import (
	"bytes"
	"os"
	"testing"

	"aead.dev/minisign"
)

// Installed versions of the app only check Ed25519 signatures, so a new
// release key, and the one in release.pub, must be that type.
func TestReleaseKeyIsEd25519(t *testing.T) {
	k, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	if alg := k.Public().(minisign.PublicKey).Algorithm(); alg != minisign.EdDSA {
		t.Errorf("a new key has algorithm %#x, not Ed25519", alg)
	}

	text, err := os.ReadFile("../../release.pub")
	if err != nil {
		t.Fatal(err)
	}
	var pub minisign.PublicKey
	if err := pub.UnmarshalText(bytes.TrimSpace(text)); err != nil {
		t.Fatal(err)
	}
	if pub.Algorithm() != minisign.EdDSA {
		t.Errorf("release.pub has algorithm %#x, not Ed25519", pub.Algorithm())
	}
}
