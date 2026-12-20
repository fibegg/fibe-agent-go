package proxy

import (
	"container/list"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const defaultMaxLeafCache = 128

// CertKeyPair holds PEM-encoded certificate and private key along with a parsed tls.Certificate.
type CertKeyPair struct {
	Cert    string // PEM
	Key     string // PEM
	TLSCert tls.Certificate
}

// CertManagerOptions configures CertificateManager.
type CertManagerOptions struct {
	// CACertPath overrides the default temp file path (<tmpdir>/fibe-proxy-ca-<pid>.pem).
	CACertPath string
	// CAKeyPath optionally persists the CA private key (mode 0600) when set.
	CAKeyPath string
	// MaxLeafCache bounds the in-memory LRU cache of minted leaf certificates (default 128).
	MaxLeafCache int
	// KeyBits sets the RSA key size (default 2048).
	KeyBits int
}

type leafCacheEntry struct {
	domain string
	pair   *CertKeyPair
}

// CertificateManager generates/loads an ephemeral RSA Root CA certificate and mints
// per-hostname leaf certificates on demand in pure Go (no openssl subprocess),
// cached in a bounded LRU map.
type CertificateManager struct {
	caCert     *x509.Certificate
	caKey      *rsa.PrivateKey
	caCertPEM  string
	caCertPath string
	caKeyPath  string
	keyBits    int
	maxCache   int
	nextSerial atomic.Int64

	mu        sync.Mutex
	lruList   *list.List
	lruLookup map[string]*list.Element
}

// NewCertificateManager initializes a CertificateManager with a fresh 2048-bit RSA CA
// (or loads an existing CA if both CACertPath and CAKeyPath already exist on disk)
// and writes the CA certificate PEM file so child processes can trust it via NODE_EXTRA_CA_CERTS.
func NewCertificateManager(opts ...CertManagerOptions) (*CertificateManager, error) {
	var o CertManagerOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.KeyBits <= 0 {
		o.KeyBits = 2048
	}
	if o.MaxLeafCache <= 0 {
		o.MaxLeafCache = defaultMaxLeafCache
	}
	caPath := o.CACertPath
	if caPath == "" {
		caPath = filepath.Join(os.TempDir(), fmt.Sprintf("fibe-proxy-ca-%d.pem", os.Getpid()))
	}

	var caCert *x509.Certificate
	var caKey *rsa.PrivateKey
	var caPEM string

	if o.CAKeyPath != "" {
		if loadedCert, loadedKey, loadedPEM, ok := tryLoadExistingCA(caPath, o.CAKeyPath); ok {
			caCert = loadedCert
			caKey = loadedKey
			caPEM = loadedPEM
		}
	}

	if caCert == nil {
		key, err := rsa.GenerateKey(rand.Reader, o.KeyBits)
		if err != nil {
			return nil, fmt.Errorf("generate proxy CA key: %w", err)
		}
		now := time.Now()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1),
			Subject: pkix.Name{
				CommonName:   "Fibe MITM Proxy CA",
				Organization: []string{"Fibe Agent (dev only)"},
			},
			NotBefore:             now.Add(-1 * time.Minute),
			NotAfter:              now.AddDate(1, 0, 0),
			BasicConstraintsValid: true,
			IsCA:                  true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageCRLSign,
			SignatureAlgorithm:    x509.SHA256WithRSA,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			return nil, fmt.Errorf("create proxy CA cert: %w", err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("parse proxy CA cert: %w", err)
		}
		caCert = parsed
		caKey = key
		caPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

		if err := os.MkdirAll(filepath.Dir(caPath), 0o755); err != nil {
			return nil, fmt.Errorf("create CA dir: %w", err)
		}
		if err := os.WriteFile(caPath, []byte(caPEM), 0o600); err != nil {
			return nil, fmt.Errorf("write CA cert PEM: %w", err)
		}
		if o.CAKeyPath != "" {
			if err := os.MkdirAll(filepath.Dir(o.CAKeyPath), 0o755); err != nil {
				return nil, fmt.Errorf("create CA key dir: %w", err)
			}
			keyPEM := pem.EncodeToMemory(&pem.Block{
				Type:  "RSA PRIVATE KEY",
				Bytes: x509.MarshalPKCS1PrivateKey(key),
			})
			if err := os.WriteFile(o.CAKeyPath, keyPEM, 0o600); err != nil {
				return nil, fmt.Errorf("write CA key PEM: %w", err)
			}
		}
	}

	cm := &CertificateManager{
		caCert:     caCert,
		caKey:      caKey,
		caCertPEM:  caPEM,
		caCertPath: caPath,
		caKeyPath:  o.CAKeyPath,
		keyBits:    o.KeyBits,
		maxCache:   o.MaxLeafCache,
		lruList:    list.New(),
		lruLookup:  make(map[string]*list.Element, o.MaxLeafCache),
	}
	cm.nextSerial.Store(time.Now().UnixMilli())
	return cm, nil
}

func tryLoadExistingCA(certPath, keyPath string) (*x509.Certificate, *rsa.PrivateKey, string, bool) {
	certBytes, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, "", false
	}
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, "", false
	}
	certBlock, _ := pem.Decode(certBytes)
	if certBlock == nil {
		return nil, nil, "", false
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil || !cert.IsCA || time.Now().After(cert.NotAfter) {
		return nil, nil, "", false
	}
	keyBlock, _ := pem.Decode(keyBytes)
	if keyBlock == nil {
		return nil, nil, "", false
	}
	var rsaKey *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes); err == nil {
		rsaKey = k
	} else if anyKey, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
		if k, ok := anyKey.(*rsa.PrivateKey); ok {
			rsaKey = k
		}
	}
	if rsaKey == nil {
		return nil, nil, "", false
	}
	return cert, rsaKey, string(certBytes), true
}

// GetCACertPath returns the path to the CA PEM file on disk.
func (cm *CertificateManager) GetCACertPath() string {
	return cm.caCertPath
}

// GetCACertPEM returns the CA certificate in PEM format.
func (cm *CertificateManager) GetCACertPEM() string {
	return cm.caCertPEM
}

// GetCACert returns the parsed X.509 CA certificate.
func (cm *CertificateManager) GetCACert() *x509.Certificate {
	return cm.caCert
}

// GetLeafCert returns a CA-signed TLS leaf certificate and key for domain, using the bounded LRU cache.
func (cm *CertificateManager) GetLeafCert(domain string) (*CertKeyPair, error) {
	cm.mu.Lock()
	if elem, ok := cm.lruLookup[domain]; ok {
		cm.lruList.MoveToFront(elem)
		pair := elem.Value.(*leafCacheEntry).pair
		cm.mu.Unlock()
		return pair, nil
	}
	cm.mu.Unlock()

	pair, err := cm.mintLeafCert(domain)
	if err != nil {
		return nil, err
	}

	cm.mu.Lock()
	defer cm.mu.Unlock()
	if elem, ok := cm.lruLookup[domain]; ok {
		cm.lruList.MoveToFront(elem)
		return elem.Value.(*leafCacheEntry).pair, nil
	}
	elem := cm.lruList.PushFront(&leafCacheEntry{domain: domain, pair: pair})
	cm.lruLookup[domain] = elem
	for cm.lruList.Len() > cm.maxCache {
		oldest := cm.lruList.Back()
		if oldest == nil {
			break
		}
		cm.lruList.Remove(oldest)
		delete(cm.lruLookup, oldest.Value.(*leafCacheEntry).domain)
	}
	return pair, nil
}

// CacheLen returns the current number of cached leaf certificates.
func (cm *CertificateManager) CacheLen() int {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.lruList.Len()
}

func (cm *CertificateManager) mintLeafCert(domain string) (*CertKeyPair, error) {
	key, err := rsa.GenerateKey(rand.Reader, cm.keyBits)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key for %s: %w", domain, err)
	}
	serial := cm.nextSerial.Add(1)
	if serial <= 1 {
		serial = 2
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject: pkix.Name{
			CommonName: domain,
		},
		NotBefore:             now.Add(-1 * time.Minute),
		NotAfter:              now.AddDate(1, 0, 0),
		BasicConstraintsValid: true,
		IsCA:                  false,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		SignatureAlgorithm:    x509.SHA256WithRSA,
	}
	if ip := net.ParseIP(domain); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{domain}
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, cm.caCert, &key.PublicKey, cm.caKey)
	if err != nil {
		return nil, fmt.Errorf("sign leaf cert for %s: %w", domain, err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse leaf tls pair for %s: %w", domain, err)
	}
	return &CertKeyPair{
		Cert:    string(certPEM),
		Key:     string(keyPEM),
		TLSCert: tlsCert,
	}, nil
}

// Cleanup removes the temporary CA PEM file (ignoring ENOENT).
func (cm *CertificateManager) Cleanup() error {
	if cm.caCertPath == "" {
		return nil
	}
	err := os.Remove(cm.caCertPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if cm.caKeyPath != "" {
		if kErr := os.Remove(cm.caKeyPath); kErr != nil && !errors.Is(kErr, os.ErrNotExist) {
			return kErr
		}
	}
	return nil
}

// CleanupStale removes leftover fibe-proxy-ca-<pid>.pem files belonging to dead processes
// from dir (defaults to os.TempDir() when dir is empty).
func CleanupStale(dir string) {
	if dir == "" {
		dir = os.TempDir()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "fibe-proxy-ca-") || !strings.HasSuffix(name, ".pem") {
			continue
		}
		pidStr := strings.TrimSuffix(strings.TrimPrefix(name, "fibe-proxy-ca-"), ".pem")
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			continue
		}
		if !isProcessAlive(pid) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func isProcessAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	// EPERM means the process exists under another user.
	return errors.Is(err, syscall.EPERM)
}
