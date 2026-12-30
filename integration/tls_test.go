package integration

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"

	"github.com/staysup/agentbus/credentials"
)

// The services these tests stand in for are https, as every service control calls
// is. Each httptest TLS server has the one certificate of its package, and the
// edge's senders trust it here.
func init() {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	defaultVia = credentials.NewSender(credentials.SenderOptions{RootsPEM: cert})
	gitVia = credentials.NewSender(credentials.SenderOptions{RootsPEM: cert, OwnConn: true, DisableCompression: true})
	openVia = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
}
