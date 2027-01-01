package smtpd

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"sync/atomic"
	"time"
)

// TLSConfig returns what a server needs to offer STARTTLS. The certificate and its
// key are read from PEM files for every connection, so that a renewed certificate is
// used at once.
//
// Without files, it makes a certificate that nobody has signed. Other mail servers
// encrypt with it all the same, because most don't check certificates.
func TLSConfig(certFile, keyFile, hostname string, log *slog.Logger) (*tls.Config, error) {
	if certFile == "" && keyFile == "" {
		cert, err := selfSigned(hostname)
		if err != nil {
			return nil, err
		}
		return &tls.Config{Certificates: []tls.Certificate{cert}}, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, errors.New("a certificate needs both its file and the file with its key")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	var last atomic.Pointer[tls.Certificate]
	last.Store(&cert)
	return &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			// A renewal may have replaced only one of the files so far.
			log.Warn("can't read the TLS certificate, so the last one is still used", "err", err)
			return last.Load(), nil
		}
		last.Store(&cert)
		return &cert, nil
	}}, nil
}

func selfSigned(hostname string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    now.Add(-24 * time.Hour), // in case a clock is wrong
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("can't make a certificate for %q: %w", hostname, err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
