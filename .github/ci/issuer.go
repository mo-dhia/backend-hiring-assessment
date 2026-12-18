// Command issuer serves synthetic grants on an isolated Compose test network.
// It is built separately from the services and never included in their images.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "generate" {
		if err := generate(); err != nil {
			log.Fatal(err)
		}
		return
	}
	for _, name := range []string{"TEST_SECRET", "TEST_WRITE", "TEST_IMPORT", "TEST_SUBJECT"} {
		if os.Getenv(name) == "" {
			log.Fatal("missing fixture configuration")
		}
	}
	pair, err := tls.LoadX509KeyPair("/cert.pem", "/key.pem")
	if err != nil {
		log.Fatal(err)
	}
	listener, err := tls.Listen("tcp", ":8443", &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("Test issuer listening.")
	s := http.Server{Handler: http.HandlerFunc(verify), ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	if err := s.Serve(listener); err != nil {
		log.Fatal(err)
	}
}

func verify(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	if r.Method != "POST" || r.URL.Path != "/check" || !ok || id != "smoke" || secret != os.Getenv("TEST_SECRET") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var scope string
	switch r.PostFormValue("token") {
	case os.Getenv("TEST_WRITE"):
		scope = "ads:write"
	case os.Getenv("TEST_IMPORT"):
		scope = "ads:import"
	default:
		_ = json.NewEncoder(w).Encode(map[string]bool{"active": false})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"active": true, "sub": os.Getenv("TEST_SUBJECT"), "scope": scope,
		"iss": "https://issuer:8443", "aud": "ads-api", "token_type": "Bearer", "exp": time.Now().Unix() + 60,
	})
}

// The CA signing key stays in memory. The caller mounts only the public
// root on the API, and only the server certificate and key on the issuer.
func generate() error {
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	pub, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	root, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, signer)
	if err != nil {
		return err
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		DNSNames: []string{"issuer"}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	cert, err := x509.CreateCertificate(rand.Reader, leaf, ca, pub, signer)
	if err != nil {
		return err
	}
	data, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	return errors.Join(write("ca.pem", "CERTIFICATE", root), write("cert.pem", "CERTIFICATE", cert), write("key.pem", "PRIVATE KEY", data))
}

func write(path, kind string, data []byte) error {
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600)
}
