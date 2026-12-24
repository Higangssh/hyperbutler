package engine

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

// TestExtraRoots: a certificate of ca.extraFile counts, next to those of Windows, and a missing
// copy is an error and not a smaller list.
func TestExtraRoots(t *testing.T) {
	l := Layout{Home: t.TempDir()}
	if p, err := ExtraRoots(&Settings{}, l); p != nil || err != nil {
		t.Fatal(p, err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "corp"}, DNSNames: []string{"provider.example"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	s := &Settings{CAExtraFile: `C:\corp.pem`, CAExtraSHA256: digest(b)}
	if _, err := ExtraRoots(s, l); err == nil || !strings.Contains(err.Error(), "no copy of it") {
		t.Fatal(err)
	}
	if err := SaveCAExtra(l, b); err != nil {
		t.Fatal(err)
	}
	pool, err := ExtraRoots(s, l)
	if err != nil {
		t.Fatal(err)
	}
	system, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Verify(x509.VerifyOptions{Roots: pool, DNSName: "provider.example"}); err != nil {
		t.Error(err)
	}
	if pool.Equal(system) {
		t.Error("nothing was added")
	}
	system.AddCert(c)
	if !pool.Equal(system) {
		t.Error("the certificates of Windows are not in it")
	}
}
