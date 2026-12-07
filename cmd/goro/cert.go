package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	"time"
)

// certFileName and keyFileName are the self-signed files persisted beside the
// database.
const (
	certFileName = "cert.pem"
	keyFileName  = "key.pem"
	certLockName = "cert.pem.lock"
)

// certLockWait bounds how long a start waits for another process that is
// minting the pair. Generation takes milliseconds, so this only matters when
// that process died mid-way.
const (
	certLockWait = 5 * time.Second
	certLockPoll = 20 * time.Millisecond
)

// loadOrCreateCert loads the self-signed certificate in dir, generating it on
// first run and reusing it afterwards.
func loadOrCreateCert(dir string) (tls.Certificate, error) {
	certPath := filepath.Join(dir, certFileName)
	keyPath := filepath.Join(dir, keyFileName)

	// Both files must be there: a certificate without its key cannot serve, and
	// is cheaper to regenerate than to explain.
	if cert, err := loadCert(certPath, keyPath); err == nil {
		return cert, nil
	}

	// The admin and api processes share this directory, so both can find no pair
	// at the same moment. Serialise the write: two pairs would leave one process
	// serving a certificate that no longer matches what is on disk.
	unlock, err := lockCert(filepath.Join(dir, certLockName))
	if err != nil {
		// A holder killed after writing the pair but before releasing the lock
		// leaves a usable pair behind: take it instead of failing the start.
		if cert, loadErr := loadCert(certPath, keyPath); loadErr == nil {
			return cert, nil
		}
		return tls.Certificate{}, err
	}
	defer unlock()

	// A concurrent starter may have been half-way through writing the pair when
	// the read above failed, so retry under the lock before judging the files.
	if cert, err := loadCert(certPath, keyPath); err == nil {
		return cert, nil
	} else if filePresent(certPath) && filePresent(keyPath) {
		// Both files are there and still do not load: a corrupt pair is refused,
		// not silently replaced.
		return tls.Certificate{}, err
	}

	certPEM, keyPEM, err := generateSelfSigned()
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	return loadCert(certPath, keyPath)
}

// lockCert takes an exclusive lock file and returns its release. A lock left by
// a killed process is a start-up blocker the error names, because breaking it
// heuristically cannot be done without re-opening the race it prevents.
func lockCert(path string) (func(), error) {
	deadline := time.Now().Add(certLockWait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("wait for %s: another process is creating the certificate; delete it if no goro process is running", path)
		}
		time.Sleep(certLockPoll)
	}
}

// filePresent reports whether path exists.
func filePresent(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// loadCert reads a certificate pair from disk.
func loadCert(certPath, keyPath string) (tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load certificate %s: %w", certPath, err)
	}
	return cert, nil
}

// generateSelfSigned mints a 10-year ECDSA P-256 certificate for localhost.
func generateSelfSigned() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}

	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{"Goro"}, CommonName: "goro"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback},
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}
