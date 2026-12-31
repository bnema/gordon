package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCheckTrustRoot(t *testing.T) {
	root := func(name string, isCA bool) *x509.Certificate {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			IsCA: isCA, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		}
		if !isCA {
			tmpl.KeyUsage = x509.KeyUsageDigitalSignature
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		require.NoError(t, err)
		cert, err := x509.ParseCertificate(der)
		require.NoError(t, err)
		return cert
	}
	require.NoError(t, checkTrustRoot(root("Gordon Internal CA - 2026 ML-DSA Root", true)))
	require.ErrorContains(t, checkTrustRoot(root("../../cron.d/x", true)), "unsafe common name")
	require.ErrorContains(t, checkTrustRoot(root("", true)), "unsafe common name")
	require.ErrorContains(t, checkTrustRoot(root("Leaf", false)), "not a CA")
}
