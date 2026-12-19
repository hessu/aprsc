package functional

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hessu/aprsc/tests/go/internal/harness"
	"github.com/hessu/aprsc/tests/go/internal/isclient"
)

// holdConn is a net.Conn which, while holding, collects everything written to
// it and sends it all in a single write when released. Over TLS this packs
// several records, one per Write of the TLS client, into one TCP write, as
// happens on a real network when a client sends many packets in a burst.
type holdConn struct {
	net.Conn
	mu      sync.Mutex
	holding bool
	held    []byte
}

func (h *holdConn) Write(b []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holding {
		h.held = append(h.held, b...)
		return len(b), nil
	}
	return h.Conn.Write(b)
}

// Hold makes the following writes wait for Release.
func (h *holdConn) Hold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holding = true
}

// Release sends the held writes in a single write and stops holding.
func (h *holdConn) Release() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holding = false
	held := h.held
	h.held = nil
	_, err := h.Conn.Write(held)
	return err
}

// A TLS client sends a burst of packets, each in a TLS record of its own,
// which arrive at the server in a single TCP segment. All of them must be
// passed on to other clients right away. OpenSSL reads ahead, so a single
// socket read picks up all the records, and SSL_read() returns only one of
// them at a time; the server used to read one record per poll event, so the
// rest of the burst sat in OpenSSL's buffer until the client sent something
// more. Reported with 16 packets of which 13 to 15 arrived.
func TestTLSRecordBurst(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)
	harness.Start(t, "basic")

	rx := isclient.Connect(t, harness.Addr(t, 55152), "N0RX")

	// the TLS listeners require a client certificate; the test suite's
	// one has the callsign N5CAL
	certDir := filepath.Join(harness.TestsDir(), "cfg-aprsc")
	caCert, err := tls.LoadX509KeyPair(filepath.Join(certDir, "tls-client-cert.pem"), filepath.Join(certDir, "tls-client-key.pem"))
	if err != nil {
		t.Fatalf("failed to load the test client certificate: %v", err)
	}
	tlsConf := tlsClientConfig(&caCert)

	var hc *holdConn
	dialer := func(addr string) (net.Conn, error) {
		tc, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return nil, err
		}
		hc = &holdConn{Conn: tc}
		c := tls.Client(hc, tlsConf)
		if err := c.Handshake(); err != nil {
			tc.Close()
			return nil, err
		}
		return c, nil
	}
	tx := isclient.Connect(t, harness.Addr(t, 55154), "N5CAL", isclient.WithPasscode("-1"), isclient.WithDialer(dialer))

	// The server reads a limited number of records per client at a time,
	// SSL_READ_ROUNDS (64), so that a fast client can not keep a worker
	// to itself. The larger burst is a few times that and still fits in
	// OpenSSL's read buffer, so the socket is empty after the first read
	// and the server has to come back for the rest on its own.
	for _, n := range []int{16, 200} {
		t.Run(fmt.Sprintf("%d records", n), func(t *testing.T) {
			var sent []string
			for i := 0; i < n; i++ {
				sent = append(sent, fmt.Sprintf("N5CAL>APRS,TCPIP*,qAC,TESTING:>burst of %d packet %d", n, i))
			}

			// Each SendLine is one TLS record; Release sends them in one write.
			hc.Hold()
			for _, p := range sent {
				tx.Send(t, p)
			}
			if err := hc.Release(); err != nil {
				t.Fatalf("failed to send the burst: %v", err)
			}

			for i, want := range sent {
				got, err := rx.ReadPacket(3 * time.Second)
				if err != nil {
					t.Fatalf("received %d of %d packets of the burst, then: %v", i, n, err)
				}
				if got != want {
					t.Fatalf("packet %d: got %q, want %q", i, got, want)
				}
			}
		})
	}
}

// testCA is a certificate authority made for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{Organization: []string{"aprsc TEST"}, CommonName: "Revoking CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key}
}

// issue makes a certificate with the given serial number and callsign.
func (ca *testCA) issue(t *testing.T, serial int64, callsign string) *tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject: pkix.Name{
			Organization: []string{"aprsc TEST"},
			ExtraNames:   []pkix.AttributeTypeAndValue{{Type: callsignOID, Value: callsign}},
		},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// writeCert writes the certificate of the CA to file.
func (ca *testCA) writeCert(t *testing.T, file string) {
	t.Helper()

	block := &pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeCRL writes a revocation list of the CA to file, revoking the
// certificates with the given serial numbers.
func (ca *testCA) writeCRL(t *testing.T, file string, revoked ...int64) {
	t.Helper()

	tmpl := &x509.RevocationList{
		Number:     big.NewInt(time.Now().UnixNano()),
		ThisUpdate: time.Now().Add(-time.Hour),
		NextUpdate: time.Now().Add(time.Hour),
	}
	for _, serial := range revoked {
		tmpl.RevokedCertificateEntries = append(tmpl.RevokedCertificateEntries, x509.RevocationListEntry{
			SerialNumber:   big.NewInt(serial),
			RevocationTime: time.Now().Add(-time.Minute),
		})
	}
	der, err := x509.CreateRevocationList(rand.Reader, tmpl, ca.cert, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	block := &pem.Block{Type: "X509 CRL", Bytes: der}
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}

// tls1Config returns the tls1 configuration without its Listen and Uplink
// lines, for a test to add its own.
func tls1Config(t *testing.T) string {
	t.Helper()

	src, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "tls1"))
	if err != nil {
		t.Fatal(err)
	}
	base := regexp.MustCompile(`(?m)^Listen .*\\\n\t.*\n`).ReplaceAllString(string(src), "")
	base = regexp.MustCompile(`(?m)^Uplink .*\n`).ReplaceAllString(base, "")
	if strings.Contains(base, "\nListen ") || strings.Contains(base, "\nUplink ") {
		t.Fatalf("could not remove the Listen and Uplink lines of the tls1 configuration")
	}
	return base
}

// A listener with tlscrl refuses the client certificates which its
// certificate revocation list revokes, and accepts the others. The list is
// read again on a configuration reload, so that a certificate revoked since
// is refused without a restart; a list which can not be loaded then leaves
// the previous one in use. A list which does not come from the CA of the
// client certificate leaves the certificate unchecked, and it is refused.
// tlscrl without tlsca is a configuration error. The option used to be read
// from the configuration and then ignored.
func TestLoginTLSRevokedCert(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	dir := t.TempDir()
	file := func(name string) string { return filepath.Join(dir, name) }
	ca := newTestCA(t)
	ca.writeCert(t, file("ca.pem"))
	good, revoked := ca.issue(t, 2, "N5CAL"), ca.issue(t, 3, "N6CAL")
	ca.writeCRL(t, file("crl.pem"), 3)
	writeServerCert(t, file("cert.pem"), file("key.pem"), "tls.example.com")

	config := func(opts string) string {
		return tls1Config(t) +
			"Listen \"Full feed\" fullfeed tcp 127.0.0.1 55152 tlskey " + file("key.pem") + " tlscert " + file("cert.pem") + opts + "\n" +
			"Listen \"Second feed\" fullfeed tcp 127.0.0.1 55580\n"
	}
	withCRL := " tlsca " + file("ca.pem") + " tlscrl " + file("crl.pem")

	s := harness.StartText(t, "tls1", config(withCRL))
	addr := harness.Addr(t, 55152)

	accepted := func(t *testing.T, call string, cert *tls.Certificate) {
		t.Helper()
		c := isclient.Connect(t, addr, call, isclient.WithPasscode("-1"), isclient.WithTLS(tlsClientConfig(cert)))
		if !c.LogResp.Verified {
			t.Errorf("login of %s with a client certificate was not verified: %q", call, c.LogResp.Raw)
		}
	}
	refused := func(t *testing.T, call string, cert *tls.Certificate, want string) {
		t.Helper()
		login := fmt.Sprintf("user %s pass -1 vers aprsc-gotest 1.0", call)
		reply, ok := isclient.LoginReply(t, addr, login, isclient.WithTLS(tlsClientConfig(cert)))
		if ok {
			t.Errorf("login %q was accepted: %q", login, reply)
		} else if reply != want {
			t.Errorf("login %q was refused with %q, want %q", login, reply, want)
		}
	}
	const isRevoked = "# Client certificate not accepted: certificate revoked"

	t.Run("certificate not revoked", func(t *testing.T) {
		accepted(t, "N5CAL", good)
	})
	t.Run("revoked certificate", func(t *testing.T) {
		refused(t, "N6CAL", revoked, isRevoked)
	})

	reloads := 0
	reload := func(t *testing.T) {
		t.Helper()
		s.Signal(syscall.SIGUSR1)
		reloads++
		s.WaitLog("Accept thread ready", 1+reloads, 10*time.Second)
	}

	t.Run("revoked since, after a reload", func(t *testing.T) {
		ca.writeCRL(t, file("crl.pem"), 2, 3)
		reload(t)
		refused(t, "N5CAL", good, isRevoked)
		refused(t, "N6CAL", revoked, isRevoked)
	})
	t.Run("nothing revoked, after a reload", func(t *testing.T) {
		ca.writeCRL(t, file("crl.pem"))
		reload(t)
		accepted(t, "N5CAL", good)
		accepted(t, "N6CAL", revoked)
	})
	t.Run("list which can not be loaded keeps the previous one", func(t *testing.T) {
		ca.writeCRL(t, file("crl.pem"), 3)
		reload(t)
		refused(t, "N6CAL", revoked, isRevoked)
		if err := os.WriteFile(file("crl.pem"), []byte("not a revocation list\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		reload(t)
		accepted(t, "N5CAL", good)
		refused(t, "N6CAL", revoked, isRevoked)
		if n := s.LogCount("keeping the previous TLS key, certificates and revocation lists"); n != 1 {
			t.Errorf("%d log lines of keeping the previous revocation lists, want 1", n)
		}
	})
	t.Run("list of another CA", func(t *testing.T) {
		newTestCA(t).writeCRL(t, file("crl.pem"))
		reload(t)
		refused(t, "N5CAL", good, "# Client certificate not accepted: unable to get certificate CRL")
	})

	t.Run("tlscrl without tlsca", func(t *testing.T) {
		cfg := file("no-tlsca")
		if err := os.WriteFile(cfg, []byte(config(" tlscrl "+file("crl.pem"))), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := harness.CheckConfigFile(t, cfg)
		if err == nil || !strings.Contains(out, "tlscrl defined without tlsca") {
			t.Errorf("a listener with tlscrl and no tlsca: configuration check gave %v, output:\n%s", err, out)
		}
	})
}

// An uplink with tlscrl does not log in to an upstream server whose
// certificate its certificate revocation list revokes. The list is read
// again when a configuration reload sets the uplinks up again.
func TestUplinkTLSRevokedCert(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	const upstreamCall = "FAKEUP"
	dir := t.TempDir()
	file := func(name string) string { return filepath.Join(dir, name) }
	ca := newTestCA(t)
	ca.writeCert(t, file("ca.pem"))
	ca.writeCRL(t, file("crl.pem"))
	// the uplink needs a certificate of its own to use TLS
	writeServerCert(t, file("cert.pem"), file("key.pem"), "tls.example.com")

	fake := isclient.ListenFakeUpstream(t, harness.AddrOn(t, "127.0.0.1", 10153), upstreamCall)
	fake.TLS = &tls.Config{Certificates: []tls.Certificate{*ca.issue(t, 2, upstreamCall)}}

	cfg := tls1Config(t) +
		"Listen \"Full feed\" fullfeed tcp 127.0.0.1 55152\n" +
		"Uplink full1 full tcp 127.0.0.1 10153 tlskey " + file("key.pem") + " tlscert " + file("cert.pem") +
		" tlsca " + file("ca.pem") + " tlscrl " + file("crl.pem") + "\n"
	s := harness.StartText(t, "tls1", cfg)

	const loggedIn = "Uplink logged in to server " + upstreamCall
	up := fake.Accept(t)
	s.WaitLog(loggedIn, 1, 5*time.Second)
	tx := isclient.Connect(t, harness.Addr(t, 55152), "N5CAL-1")
	const pkt = "SRC>DST,qAR,IGATE:to an upstream which is not revoked"
	tx.Send(t, pkt)
	if got, err := up.ReadPacket(isclient.DefaultTimeout); err != nil || got != pkt {
		t.Errorf("fake upstream: got %q (%v), want %q", got, err, pkt)
	}

	// revoke the upstream's certificate
	ca.writeCRL(t, file("crl.pem"), 2)
	s.Signal(syscall.SIGUSR1)
	if p, err := fake.TryAccept(t); err == nil {
		t.Errorf("the server logged in to an upstream with a revoked certificate")
	} else if p == nil {
		t.Fatal(err)
	}
	s.WaitLog("TLS server cert validation failed", 1, 5*time.Second)
	if n := s.LogCount(loggedIn); n != 1 {
		t.Errorf("%d uplink logins in the log, want 1", n)
	}
}
