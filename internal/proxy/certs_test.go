package proxy

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func parseCertPEM(t *testing.T, certPEM string) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode([]byte(certPEM))
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

func TestCertificateManagerGeneratesCAAndSignedLeaves(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "fibe-proxy-ca-test.pem")
	cm, err := NewCertificateManager(CertManagerOptions{
		CACertPath:   caPath,
		MaxLeafCache: 16,
	})
	require.NoError(t, err)
	defer func() { _ = cm.Cleanup() }()

	info, err := os.Stat(cm.GetCACertPath())
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	pemBytes, err := os.ReadFile(cm.GetCACertPath())
	require.NoError(t, err)
	require.Contains(t, string(pemBytes), "-----BEGIN CERTIFICATE-----")

	caCert := parseCertPEM(t, cm.GetCACertPEM())
	require.Equal(t, "Fibe MITM Proxy CA", caCert.Subject.CommonName)
	require.Equal(t, []string{"Fibe Agent (dev only)"}, caCert.Subject.Organization)
	require.True(t, caCert.IsCA)

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	for domain := range ProviderDomainMap {
		leaf, err := cm.GetLeafCert(domain)
		require.NoError(t, err)
		require.Contains(t, leaf.Cert, "-----BEGIN CERTIFICATE-----")
		require.Contains(t, leaf.Key, "-----BEGIN RSA PRIVATE KEY-----")

		leafCert := parseCertPEM(t, leaf.Cert)
		require.Equal(t, domain, leafCert.Subject.CommonName)
		require.Equal(t, []string{domain}, leafCert.DNSNames)
		_, err = leafCert.Verify(x509.VerifyOptions{
			Roots:   pool,
			DNSName: domain,
		})
		require.NoError(t, err)
	}

	// Cached leaf returns identical PEM without regenerating.
	first, err := cm.GetLeafCert("api.anthropic.com")
	require.NoError(t, err)
	second, err := cm.GetLeafCert("api.anthropic.com")
	require.NoError(t, err)
	require.Equal(t, first.Cert, second.Cert)
	require.Equal(t, first.Key, second.Key)

	// Cleanup removes CA PEM file.
	require.NoError(t, cm.Cleanup())
	_, err = os.Stat(caPath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCertificateManagerLRUEvictionAndReload(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	keyPath := filepath.Join(dir, "ca-key.pem")

	cm, err := NewCertificateManager(CertManagerOptions{
		CACertPath:   caPath,
		CAKeyPath:    keyPath,
		MaxLeafCache: 2,
	})
	require.NoError(t, err)
	defer func() { _ = cm.Cleanup() }()

	_, err = cm.GetLeafCert("a.example.com")
	require.NoError(t, err)
	_, err = cm.GetLeafCert("b.example.com")
	require.NoError(t, err)
	require.Equal(t, 2, cm.CacheLen())

	// Touch a.example.com so b.example.com becomes LRU.
	aCert, err := cm.GetLeafCert("a.example.com")
	require.NoError(t, err)

	_, err = cm.GetLeafCert("c.example.com")
	require.NoError(t, err)
	require.Equal(t, 2, cm.CacheLen())

	// a.example.com should still be cached (same cert), while b.example.com was evicted.
	aCert2, err := cm.GetLeafCert("a.example.com")
	require.NoError(t, err)
	require.Equal(t, aCert.Cert, aCert2.Cert)

	// Reload existing CA from disk without regenerating.
	cmReloaded, err := NewCertificateManager(CertManagerOptions{
		CACertPath: caPath,
		CAKeyPath:  keyPath,
	})
	require.NoError(t, err)
	require.Equal(t, cm.GetCACertPEM(), cmReloaded.GetCACertPEM())
}

func TestCleanupStaleRemovesDeadPIDOnly(t *testing.T) {
	dir := t.TempDir()
	liveFile := filepath.Join(dir, "fibe-proxy-ca-"+strconv.Itoa(os.Getpid())+".pem")
	deadFile := filepath.Join(dir, "fibe-proxy-ca-99999999.pem")
	otherFile := filepath.Join(dir, "unrelated.pem")

	require.NoError(t, os.WriteFile(liveFile, []byte("live"), 0o600))
	require.NoError(t, os.WriteFile(deadFile, []byte("dead"), 0o600))
	require.NoError(t, os.WriteFile(otherFile, []byte("other"), 0o600))

	CleanupStale(dir)

	_, err := os.Stat(liveFile)
	require.NoError(t, err)
	_, err = os.Stat(deadFile)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(otherFile)
	require.NoError(t, err)
}
