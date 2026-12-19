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

// Two reloads back to back, with traffic flowing: the second SIGUSR1 goes
// out as soon as the first configuration has been read, while the accept and
// http threads may still be applying it. Reading a configuration frees the
// listener, peer and http configuration lists those threads walk, so the
// main thread defers the second read until they have caught up. The uplink
// thread takes its new configuration from where read_config() left it, and
// a read while the previous one is still waiting there rejects the new
// configuration, so the read is deferred for it too. Both reloads
// must be read and applied, and the server must keep working.
func TestReloadBackToBack(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	src, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "basic"))
	if err != nil {
		t.Fatal(err)
	}

	s := harness.Start(t, "basic")
	client := isclient.Connect(t, harness.Addr(t, 55152), "N5CAL-1")
	udp := isclient.ListenUDPPeer(t, harness.AddrOn(t, "127.0.0.1", 16405), harness.AddrOn(t, "127.0.0.1", 16404))

	// packets both ways, from the client to the UDP peer and back, for the
	// whole time; the readers drain what comes out
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := client.SendLine(fmt.Sprintf("N5CAL-1>APRS:>from the client %d", i)); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := udp.SendLine(fmt.Sprintf("P%d>APRS,qAR,PEER1:>from the peer %d", i%50, i)); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			client.ReadPacket(200 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			udp.ReadPacket(200 * time.Millisecond)
		}
	}()

	const readOK = "New configuration read successfully"
	const acceptOK = "Accept thread ready"
	const httpOK = "HTTP thread ready"
	reads, accepts, https := s.LogCount(readOK), s.LogCount(acceptOK), s.LogCount(httpOK)
	if accepts != 1 || https != 1 {
		t.Fatalf("the server started with %d %q and %d %q lines in its log, want 1 of each", accepts, acceptOK, https, httpOK)
	}

	const rounds = 4
	for i := 0; i < rounds; i++ {
		s.ReplaceConfig(string(src))
		s.Signal(syscall.SIGUSR1)
		s.WaitLog(readOK, reads+1, 10*time.Second)
		// the previous configuration is being applied now
		s.Signal(syscall.SIGUSR1)
		s.WaitLog(readOK, reads+2, 10*time.Second)
		reads += 2
	}

	// each configuration read was applied by both threads, and the uplink
	// thread took each new uplink configuration
	s.WaitLog(acceptOK, accepts+2*rounds, 10*time.Second)
	s.WaitLog(httpOK, https+2*rounds, 10*time.Second)
	if n := s.LogCount("New uplink config discarded"); n != 0 {
		t.Errorf("the uplink configuration of a reload was discarded %d times", n)
	}
	t.Logf("%d reloads, deferred %d times", 2*rounds, s.LogCount("Reconfiguration deferred"))

	close(stop)
	wg.Wait()

	// drain what the load left behind, and check that packets still go
	// through both ways
	for {
		if _, err := client.ReadPacket(300 * time.Millisecond); err != nil {
			break
		}
	}
	for {
		if _, err := udp.ReadPacket(300 * time.Millisecond); err != nil {
			break
		}
	}
	const fromClient = "SRC>DST,qAR,IGATE:from the client after the reloads"
	isclient.TxRx(t, client, udp, fromClient, fromClient)
	const fromPeer = "SRC>DST,qAR,IGATE:from the peer after the reloads"
	isclient.TxRx(t, udp, client, fromPeer, fromPeer)

	s.Stop()
}

// A reload which changes WorkerThreads makes the accept thread stop and
// restart the uplink thread. The uplink thread takes a new configuration
// within 200 ms of the read, so it has usually taken this one, and often
// connected the uplink with it, before being stopped: uplink_stop() must
// hand the configuration back for the restarted thread, with the links
// marked as not connected, or the server runs without uplinks until the
// next reload. The restarted thread connects the uplink on its first round,
// and the uplink must carry packets.
func TestReloadWorkerCount(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	src, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "\nWorkerThreads 3\n") {
		t.Fatal("the basic configuration no longer says WorkerThreads 3")
	}

	fake := isclient.ListenFakeUpstream(t, harness.AddrOn(t, "127.0.0.1", 10153), "FAKEUP")
	s := harness.Start(t, "basic")
	client := isclient.Connect(t, harness.Addr(t, 55152), "N5CAL-1")
	up := fake.Accept(t)
	isclient.TxRx(t, up, client, "SRC>DST,qAR,IGATE:before the reloads", "SRC>DST,qAR,IGATE:before the reloads")

	const picking = "Uplink: 1 uplinks configured, 0 are connected, need to pick new"
	const stopped = "Uplink thread has terminated."

	for i, workers := range []string{"WorkerThreads 4", "WorkerThreads 3"} {
		reads := s.LogCount("New configuration read successfully")
		s.ReplaceConfig(strings.Replace(string(src), "\nWorkerThreads 3\n", "\n"+workers+"\n", 1))
		s.Signal(syscall.SIGUSR1)
		s.WaitLog("New configuration read successfully", reads+1, 10*time.Second)
		s.WaitLog(stopped, i+1, 10*time.Second)
		// the restarted thread tries the uplink on its first round, right
		// away. With the states of the handed-back links left as they
		// were, it would find a connected uplink and skip a 4-second
		// round, or never connect.
		s.WaitLogAfter(stopped, i+1, picking, 2*time.Second)

		// the server drops the old uplink, and possibly one it connected
		// with the new configuration just before the thread was stopped;
		// the one from the restarted thread stays up and carries packets
		up = fake.AcceptLive(t, 500*time.Millisecond)
		packet := fmt.Sprintf("SRC>DST,qAR,IGATE:after reload %d", i)
		isclient.TxRx(t, up, client, packet, packet)
	}

	s.Stop()
}

// A UDP listener removed by a reload while TCP clients are connected on the
// same port. Every TCP client holds a reference to the UDP socket of its
// port, so the socket outlives its listener. A client which then logs in on
// that port asking for a UDP feed must get its login reply without a UDP
// feed, and the worker must keep running. The removed listener's port
// accounter used to be freed while the UDP socket still pointed to it, new
// clients still found the socket, and a worker locked the accounter's mutex
// in freed memory when a client asked for UDP, and hung there (T2CSNGRAD,
// 2026-10-31).
func TestReloadRemovedUDPListener(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	src, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	const udpListener = "Listen \"Full feed with, UDP\"   fullfeed    udp ::0      55152\n"
	if !strings.Contains(string(src), udpListener) {
		t.Fatalf("the basic configuration has no line %q", udpListener)
	}

	// Without the peer groups: a reload closes their listeners and opens
	// them again, and the new port accounters would reuse the freed one.
	cfg := regexp.MustCompile(`(?m)^PeerGroup .*\\\n(?:\t.*\\\n)*\t.*\n`).ReplaceAllString(string(src), "")
	if strings.Contains(cfg, "PeerGroup") {
		t.Fatalf("could not remove the PeerGroup lines of the basic configuration")
	}

	s := harness.StartText(t, "basic", cfg)
	tx := isclient.Connect(t, harness.Addr(t, 55580), "N5CAL-1")
	// a TCP client on the port keeps the UDP socket referenced
	holder := isclient.Connect(t, harness.Addr(t, 55152), "N5CAL-2")

	s.ReplaceConfig(strings.Replace(cfg, udpListener, "", 1))
	s.Signal(syscall.SIGUSR1)
	s.WaitLog("Accept thread ready", 2, 10*time.Second)
	// the log names the protocol, which tells the UDP listener from the
	// TCP one on the same address and port
	removed := fmt.Sprintf("(udp [::]:%d) no longer in configuration", harness.Port(t, 55152))
	if n := s.LogCount(removed); n != 1 {
		t.Errorf("%d log lines %q, want 1", n, removed)
	}

	// enough logins to land on every worker
	for i := 0; i < 6; i++ {
		call := fmt.Sprintf("N5CAL-%d", 10+i)
		login := fmt.Sprintf("user %s pass %s vers aprsc-gotest 1.0 UDP %d", call, isclient.Passcode(call), harness.Port(t, 51342))
		reply, accepted := isclient.LoginReply(t, harness.Addr(t, 55152), login)
		if !accepted {
			t.Fatalf("login %d with a UDP port after the UDP listener was removed: reply %q, want a logresp", i, reply)
		}
		packet := fmt.Sprintf("SRC>DST,qAR,N5CAL-1:after the reload %d", i)
		isclient.TxRx(t, tx, holder, packet, packet)
	}

	// the clients had no UDP feed: they are closed as TCP ones
	s.WaitLog("(N5CAL-15) closed", 1, 5*time.Second)
	if n := s.LogCount("Client TCP+UDP"); n != 0 {
		t.Errorf("%d clients got a UDP feed from the removed UDP listener", n)
	}

	s.Stop()
}

// A reload which changes the name of a listener, the comment shown in the
// status view. The listener stays on the same address and port, so the accept
// thread updates it in place instead of opening it again, and the new name
// must show on the status page. The new configuration also has an uplink
// which cannot connect, as in the report.
func TestReloadListenerName(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	src, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	const oldName = "Full feed with"
	const newName = "Full feed, renamed"
	oldLine := `Listen "` + oldName + `"`
	if n := strings.Count(string(src), oldLine); n != 1 {
		t.Fatalf("the basic configuration has %d lines %q, want 1", n, oldLine)
	}

	cfg := strings.Replace(string(src), oldLine, `Listen "`+newName+`"`, 1)
	const uplink = "\nUplink full1 full tcp 127.0.0.1 10153\n"
	if !strings.Contains(cfg, uplink) {
		t.Fatalf("the basic configuration has no line %q", uplink)
	}
	cfg = strings.Replace(cfg, uplink, uplink+"Uplink down full tcp 127.0.0.1 54153\n", 1)

	s := harness.Start(t, "basic")

	names := func() []string {
		var names []string
		for _, l := range getStatus(t).Listeners {
			n, _ := l["name"].(string)
			names = append(names, n)
		}
		return names
	}
	hasName := func(names []string, want string) bool {
		for _, n := range names {
			if n == want {
				return true
			}
		}
		return false
	}
	if got := names(); !hasName(got, oldName) || hasName(got, newName) {
		t.Fatalf("listener names before the reload: %q, want %q and not %q", got, oldName, newName)
	}

	s.ReplaceConfig(cfg)
	s.Signal(syscall.SIGUSR1)
	s.WaitLog("New configuration read successfully", 1, 10*time.Second)
	s.WaitLog("Accept thread ready", 2, 10*time.Second)

	// status.json can be cached for a tick or two
	deadline := time.Now().Add(5 * time.Second)
	var got []string
	for {
		got = names()
		if (hasName(got, newName) && !hasName(got, oldName)) || time.Now().After(deadline) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !hasName(got, newName) || hasName(got, oldName) {
		t.Errorf("listener names after the reload: %q, want %q and not %q", got, newName, oldName)
	}

	s.Stop()
}

// A reload which stops at an error in the configuration file, and the
// next one, with the error fixed. The failed read used to leave what it had
// parsed before the error, and the next read added to it: a Listen line
// with a new port was there twice, and the port was bound twice, and a value
// set only by the failed file was applied by the next one.
func TestReloadAfterFailedRead(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	src, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	const extra = "Listen \"Extra\" fullfeed tcp 0.0.0.0 56152\n"

	s := harness.Start(t, "basic")
	tx := isclient.Connect(t, harness.Addr(t, 55580), "N5CAL-1")

	// the error is after the new listener and the fake version
	s.ReplaceConfig(string(src) + "fake_version stale-1.0\n" + extra + "NoSuchDirective here\n")
	s.Signal(syscall.SIGUSR1)
	s.WaitLog("New configuration was not successfully read", 1, 10*time.Second)

	s.ReplaceConfig(string(src) + extra)
	s.Signal(syscall.SIGUSR1)
	s.WaitLog("New configuration read successfully", 1, 10*time.Second)
	s.WaitLog("Accept thread ready", 2, 10*time.Second)

	bound := fmt.Sprintf("Binding listening TCP socket: 0.0.0.0:%d", harness.Port(t, 56152))
	if n := s.LogCount(bound); n != 1 {
		t.Errorf("%d log lines %q, want 1", n, bound)
	}

	rx := isclient.Connect(t, harness.Addr(t, 56152), "N5CAL-2")
	isclient.TxRx(t, tx, rx, "SRC>DST,qAR,N5CAL-1:after the reloads", "SRC>DST,qAR,N5CAL-1:after the reloads")

	lines := isclient.PreLogin(t, harness.Addr(t, 55152), "user N5CAL-3 pass -1 vers aprsc-gotest 1.0")
	if len(lines) == 0 || strings.Contains(lines[0], "stale-1.0") {
		t.Errorf("server banner after the reloads: %q, want one without the fake version of the failed read", lines)
	}

	s.Stop()
}

// Reloads of configurations which are not good: one which reads fine but
// does not pass validation, as it has no PassCode, and one with an error
// in the file after the directives which were read. Neither may change
// anything in the running server. The first one used to be applied in
// full, uplinks included, although the reload was reported as failed, and
// the plain values, such as MaxClients, were set as soon as the line was
// read, in both cases.
func TestReloadFailedKeepsConfig(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	b, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	const passcode = "\nPassCode   31421\n"
	const uplink = "\nUplink full1 full tcp 127.0.0.1 10153\n"
	if !strings.Contains(src, passcode) || !strings.Contains(src, uplink) {
		t.Fatal("the basic configuration no longer has the PassCode and Uplink lines of this test")
	}

	fake := isclient.ListenFakeUpstream(t, harness.AddrOn(t, "127.0.0.1", 10153), "FAKEUP")
	s := harness.Start(t, "basic")
	client := isclient.Connect(t, harness.Addr(t, 55152), "N5CAL-1")
	up := fake.Accept(t)

	// with MaxClients 1 applied the server would be full with the one client
	const changes = "fake_version stale-1.0\nMaxClients 1\n"
	invalid := strings.Replace(src, passcode, "\n", 1)
	invalid = strings.Replace(invalid, uplink, "\n", 1) + changes

	for i, c := range []struct{ name, config string }{
		{"validation", invalid},
		{"parse error", src + changes + "NoSuchDirective here\n"},
	} {
		s.ReplaceConfig(c.config)
		s.Signal(syscall.SIGUSR1)
		s.WaitLog("New configuration was not successfully read", i+1, 10*time.Second)

		lines := isclient.PreLogin(t, harness.Addr(t, 55152), "user N5CAL-3 pass -1 vers aprsc-gotest 1.0")
		if len(lines) == 0 || strings.Contains(lines[0], "stale-1.0") || strings.Contains(lines[0], "full") {
			t.Errorf("%s: server banner after the failed reload: %q, want the one of the running configuration", c.name, lines)
		}
	}

	if n := s.LogCount("New configuration read successfully"); n != 0 {
		t.Errorf("%d configurations read successfully, want 0", n)
	}

	// the uplink of the running configuration is still there
	isclient.TxRx(t, up, client, "SRC>DST,qAR,IGATE:after the reloads", "SRC>DST,qAR,IGATE:after the reloads")

	s.Stop()
}

// A directive taken out of the configuration file goes back to its default
// on a reload. The plain values, such as MaxClients, used to stay as the
// previous configuration had set them, until a restart.
func TestReloadRemovedDirective(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	b, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(strings.ToLower(src), "maxclients") {
		t.Fatal("the basic configuration has a MaxClients of its own now")
	}

	s := harness.Start(t, "basic")
	isclient.Connect(t, harness.Addr(t, 55152), "N5CAL-1")

	banner := func() string {
		lines := isclient.PreLogin(t, harness.Addr(t, 55152), "user N5CAL-3 pass -1 vers aprsc-gotest 1.0")
		if len(lines) == 0 {
			t.Fatal("no banner from the server")
		}
		return lines[0]
	}

	// full with the one client
	s.ReplaceConfig(src + "MaxClients 1\n")
	s.Signal(syscall.SIGUSR1)
	s.WaitLog("New configuration read successfully", 1, 10*time.Second)
	if got := banner(); !strings.Contains(got, "Server full") {
		t.Fatalf("banner with MaxClients 1 and a client connected: %q, want Server full", got)
	}

	s.ReplaceConfig(src)
	s.Signal(syscall.SIGUSR1)
	s.WaitLog("New configuration read successfully", 2, 10*time.Second)
	if got := banner(); strings.Contains(got, "full") {
		t.Errorf("banner after MaxClients was removed: %q, want the default MaxClients back", got)
	}

	s.Stop()
}

// writeServerCert writes a self-signed server certificate with the common
// name cn, and its key, to the files cert and key.
func writeServerCert(t *testing.T, cert, key, cn string) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{Organization: []string{"aprsc TEST"}, CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	for file, block := range map[string]*pem.Block{
		cert: {Type: "CERTIFICATE", Bytes: der},
		key:  {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The TLS settings of a listener which stays on the same protocol, address
// and port are applied by a configuration reload: a renewed certificate in
// the same files, other files, and TLS switched off and on. A reload with a
// certificate which can not be loaded keeps the previous one on a TLS
// listener, and closes a listener which was to switch from plaintext to TLS;
// the server goes on in both cases. A client which connected before the
// reloads is not disturbed by them. The listener used to keep the TLS
// context it was opened with until a restart.
func TestReloadListenerTLS(t *testing.T) {
	harness.Parallel(t)
	harness.RequireAprsc(t)

	dir := t.TempDir()
	certA, keyA := filepath.Join(dir, "a-cert.pem"), filepath.Join(dir, "a-key.pem")
	certB, keyB := filepath.Join(dir, "b-cert.pem"), filepath.Join(dir, "b-key.pem")
	writeServerCert(t, certA, keyA, "first.example.com")
	writeServerCert(t, certB, keyB, "other.example.com")

	src, err := os.ReadFile(filepath.Join(harness.TestsDir(), "cfg-aprsc", "tls1"))
	if err != nil {
		t.Fatal(err)
	}
	base := regexp.MustCompile(`(?m)^Listen .*\\\n\t.*\n`).ReplaceAllString(string(src), "")
	if strings.Contains(base, "\nListen ") {
		t.Fatalf("could not remove the Listen lines of the tls1 configuration")
	}
	config := func(tls string) string {
		return base +
			"Listen \"Full feed\" fullfeed tcp 127.0.0.1 55152" + tls + "\n" +
			"Listen \"Second feed\" fullfeed tcp 127.0.0.1 55580\n"
	}
	withTLS := func(cert, key string) string { return " tlskey " + key + " tlscert " + cert }

	s := harness.StartText(t, "tls1", config(withTLS(certA, keyA)))
	addr := harness.Addr(t, 55152)

	// logs in over TLS, and returns the common name of the server's
	// certificate
	serverCN := func(call string) string {
		t.Helper()
		var cn string
		conf := &tls.Config{
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				cn = cs.PeerCertificates[0].Subject.CommonName
				return nil
			},
		}
		login := fmt.Sprintf("user %s pass %s vers aprsc-gotest 1.0", call, isclient.Passcode(call))
		if reply, accepted := isclient.LoginReply(t, addr, login, isclient.WithTLS(conf)); !accepted {
			t.Fatalf("TLS login as %s: reply %q, want a logresp", call, reply)
		}
		return cn
	}
	reloads := 0
	reload := func(text string) {
		t.Helper()
		s.ReplaceConfig(text)
		s.Signal(syscall.SIGUSR1)
		reloads++
		s.WaitLog("Accept thread ready", 1+reloads, 10*time.Second)
	}
	wantCN := func(call, want string) {
		t.Helper()
		if cn := serverCN(call); cn != want {
			t.Errorf("the server certificate is of %q, want %q", cn, want)
		}
	}

	wantCN("N5CAL-1", "first.example.com")
	rx := isclient.Connect(t, addr, "N5CAL-9", isclient.WithTLS(&tls.Config{InsecureSkipVerify: true}))
	tx := isclient.Connect(t, harness.Addr(t, 55580), "N5CAL-8")

	t.Run("renewed certificate in the same files", func(t *testing.T) {
		writeServerCert(t, certA, keyA, "renewed.example.com")
		reload(config(withTLS(certA, keyA)))
		wantCN("N5CAL-2", "renewed.example.com")
	})

	t.Run("other files", func(t *testing.T) {
		reload(config(withTLS(certB, keyB)))
		wantCN("N5CAL-3", "other.example.com")
	})

	t.Run("failing certificate keeps the previous one", func(t *testing.T) {
		reload(config(withTLS(filepath.Join(dir, "missing-cert.pem"), keyB)))
		wantCN("N5CAL-4", "other.example.com")
		if n := s.LogCount("keeping the previous TLS key, certificates and revocation lists"); n != 1 {
			t.Errorf("%d log lines of keeping the previous certificate, want 1", n)
		}
	})

	t.Run("TLS off", func(t *testing.T) {
		reload(config(""))
		login := fmt.Sprintf("user N5CAL-5 pass %s vers aprsc-gotest 1.0", isclient.Passcode("N5CAL-5"))
		if reply, accepted := isclient.LoginReply(t, addr, login); !accepted {
			t.Errorf("plaintext login after TLS was switched off: reply %q, want a logresp", reply)
		}
	})

	t.Run("TLS on", func(t *testing.T) {
		reload(config(withTLS(certA, keyA)))
		wantCN("N5CAL-6", "renewed.example.com")
	})

	// the TLS client from before the reloads is still there
	packet := "SRC>DST,qAR,N5CAL-8:after the reloads"
	isclient.TxRx(t, tx, rx, packet, packet)

	t.Run("failing switch to TLS closes the listener", func(t *testing.T) {
		reload(config(""))
		reload(config(withTLS(filepath.Join(dir, "missing-cert.pem"), keyA)))
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			c.Close()
			t.Errorf("the listener which failed to switch to TLS still accepts connections")
		}
		if !s.Running() {
			t.Fatalf("the server stopped")
		}
		// a second reload finds the listener closed, and fails to open
		// it; that must not stop the server either
		reload(config(withTLS(filepath.Join(dir, "missing-cert.pem"), keyA)))
		if !s.Running() {
			t.Fatalf("the server stopped on the second reload with the failing certificate")
		}
		if n := s.LogCount("configured listeners, going on without them"); n != 2 {
			t.Errorf("%d log lines of going on without the failed listener, want 2", n)
		}
		packet := "SRC>DST,qAR,N5CAL-8:after the listener closed"
		rx2 := isclient.Connect(t, harness.Addr(t, 55580), "N5CAL-7")
		isclient.TxRx(t, tx, rx2, packet, packet)

		// and it opens again with a certificate which loads
		reload(config(withTLS(certA, keyA)))
		wantCN("N5CAL-10", "renewed.example.com")
	})
}
