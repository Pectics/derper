package derper_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tailscale.com/derp"
	"tailscale.com/derp/derphttp"
	"tailscale.com/net/netmon"
	"tailscale.com/net/stun"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

const (
	tlsPort  = 8443
	stunPort = 53478
	stateDir = "/var/lib/derper"
)

func TestCLI(t *testing.T) {
	image := testImage(t)
	version := os.Getenv("DERPER_VERSION")
	if version == "" {
		t.Fatal("set DERPER_VERSION to the upstream release tag")
	}
	output := docker(t, "run", "--rm", image, "-version")
	if !strings.HasPrefix(output, strings.TrimPrefix(version, "v")+"-t") {
		t.Fatalf("expected release %s with source revision, got %q", version, output)
	}
	help := docker(t, "run", "--rm", image, "-help")
	for _, flag := range []string{"-a", "-c", "-certmode", "-certdir", "-http-port", "-stun-port", "-socket", "-verify-clients"} {
		if !strings.Contains(help, "\n  "+flag+" ") && !strings.Contains(help, "\n  "+flag+"\n") {
			t.Errorf("native help is missing %s", flag)
		}
	}
}

func TestIPCertificateAndPersistence(t *testing.T) {
	volume := createVolume(t)
	args := []string{
		"-hostname=127.0.0.1", "-certmode=manual", "-certdir=" + stateDir + "/certs",
		"-stun-port=53478",
	}
	container := startDERP(t, volume, nil, args...)
	address := waitForTLS(t, container)
	checkSTUN(t, container)
	checkHTTPDisabled(t, container)

	certPath := stateDir + "/certs/127.0.0.1.crt"
	tlsKeyPath := stateDir + "/certs/127.0.0.1.key"
	nodeKeyPath := stateDir + "/derper.key"
	cert := copyFile(t, container, certPath)
	tlsKey := copyFile(t, container, tlsKeyPath)
	nodeKey := copyFile(t, container, nodeKeyPath)
	block, _ := pem.Decode(cert)
	if block == nil {
		t.Fatal("generated certificate is not PEM")
	}
	pin := fmt.Sprintf("sha256-raw:%x", sha256.Sum256(block.Bytes))
	if !strings.Contains(docker(t, "logs", container), pin) {
		t.Fatal("startup logs did not provide the generated certificate's fingerprint")
	}

	region := derpRegion(t, "127.0.0.1", address, pin)
	serverKey := checkRelay(t, region)
	withWrongPin := derpRegion(t, "127.0.0.1", address, "sha256-raw:"+strings.Repeat("0", 64))
	client := derpClient(t, withWrongPin, key.NewNode(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err == nil || !strings.Contains(err.Error(), "cert hash does not match") {
		t.Fatalf("expected wrong fingerprint to be rejected, got %v", err)
	}

	stopDERP(t, container)
	docker(t, "start", container)
	if got := checkRelay(t, derpRegion(t, "127.0.0.1", waitForTLS(t, container), pin)); got != serverKey {
		t.Fatal("DERP identity changed on restart")
	}
	stopDERP(t, container)
	docker(t, "rm", container)

	recreated := startDERP(t, volume, nil, args...)
	if got := checkRelay(t, derpRegion(t, "127.0.0.1", waitForTLS(t, recreated), pin)); got != serverKey {
		t.Fatal("DERP identity changed on recreation")
	}
	for path, expected := range map[string][]byte{certPath: cert, tlsKeyPath: tlsKey, nodeKeyPath: nodeKey} {
		if !bytes.Equal(copyFile(t, recreated, path), expected) {
			t.Errorf("persisted file %s changed on recreation", path)
		}
	}
	stopDERP(t, recreated)
}

func TestExternalCertificateAndLocalAPI(t *testing.T) {
	const name = "derper.test"
	certDir := t.TempDir()
	roots := issueCertificate(t, certDir, name)
	allowedKey := key.NewNode()
	deniedKey := key.NewNode()

	// Exercise the upstream LocalAPI contract through a Unix socket. A real
	// tailscaled netmap and Tailnet policy are covered by the README procedure.
	requests := make(chan string, 8)
	socketDir := t.TempDir()
	if err := os.Chmod(socketDir, 0755); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(socketDir, "tailscaled.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(socket, 0666); err != nil {
		listener.Close()
		t.Fatal(err)
	}
	localAPI := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/localapi/v0/whois" {
			http.Error(w, "unexpected LocalAPI request", http.StatusBadRequest)
			return
		}
		node := r.URL.Query().Get("addr")
		requests <- node
		if node != allowedKey.Public().String() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"Node":{"Key":%q},"UserProfile":{}}`, node)
	})}
	go localAPI.Serve(listener)
	t.Cleanup(func() { localAPI.Close() })

	container := startDERP(t, createVolume(t), []string{
		"--mount", "type=bind,src=" + certDir + ",dst=/certs,readonly",
		"--mount", "type=bind,src=" + socketDir + ",dst=/run/tailscale,readonly",
	}, "-hostname="+name, "-certmode=manual", "-certdir=/certs", "-stun=false",
		"-verify-clients", "-socket=/run/tailscale/tailscaled.sock")
	region := derpRegion(t, name, waitForTLS(t, container), "")
	allowed := derpClient(t, region, allowedKey, roots)
	connect(t, allowed)
	if _, ok := receive(t, allowed).(derp.ServerInfoMessage); !ok {
		t.Fatal("allowed node did not receive DERP server info")
	}
	checkLookup(t, requests, allowedKey.Public())

	denied := derpClient(t, region, deniedKey, roots)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := denied.Connect(ctx); err == nil {
		if message, err := recv(denied); err == nil {
			t.Fatalf("unknown node received a DERP message: %T", message)
		}
	}
	checkLookup(t, requests, deniedKey.Public())
	if logs := docker(t, "logs", container); !strings.Contains(logs, "not authorized (not found in local tailscaled)") {
		t.Fatalf("expected rejection from LocalAPI lookup, got logs:\n%s", logs)
	}
	stopDERP(t, container)
}

func testImage(t *testing.T) string {
	t.Helper()
	image := os.Getenv("DERPER_IMAGE")
	if image == "" {
		t.Fatal("set DERPER_IMAGE to the local image under test")
	}
	return image
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func createVolume(t *testing.T) string {
	t.Helper()
	volume := docker(t, "volume", "create")
	t.Cleanup(func() { docker(t, "volume", "rm", volume) })
	return volume
}

func startDERP(t *testing.T, volume string, mounts []string, flags ...string) string {
	t.Helper()
	args := []string{
		"run", "--detach", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--read-only", "--mount", "type=volume,src=" + volume + ",dst=" + stateDir,
		"--publish", fmt.Sprintf("127.0.0.1::%d/tcp", tlsPort),
		"--publish", fmt.Sprintf("127.0.0.1::%d/udp", stunPort),
		"--publish", "127.0.0.1::80/tcp",
	}
	args = append(args, mounts...)
	args = append(args, testImage(t), fmt.Sprintf("-a=:%d", tlsPort), "-http-port=-1", "-c="+stateDir+"/derper.key")
	container := docker(t, append(args, flags...)...)
	t.Cleanup(func() {
		if exec.Command("docker", "inspect", container).Run() == nil {
			if t.Failed() {
				t.Log(docker(t, "logs", container))
			}
			docker(t, "rm", "-f", container)
		}
	})
	return container
}

func stopDERP(t *testing.T, container string) {
	t.Helper()
	docker(t, "stop", "--time", "10", container)
	if exitCode := docker(t, "inspect", "--format", "{{.State.ExitCode}}", container); exitCode != "0" {
		t.Fatalf("derper exited with %s after SIGTERM", exitCode)
	}
}

func waitForTLS(t *testing.T, container string) string {
	t.Helper()
	address := docker(t, "port", container, fmt.Sprintf("%d/tcp", tlsPort))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", address, 500*time.Millisecond)
		if err == nil {
			conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			// A Docker port proxy can accept TCP before derper starts listening.
			// An actual HTTP response on the TLS socket confirms readiness.
			fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
			response := make([]byte, 12)
			_, err := conn.Read(response)
			conn.Close()
			if err == nil && bytes.HasPrefix(response, []byte("HTTP/")) {
				return address
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("derper did not listen on %s", address)
	return ""
}

func checkHTTPDisabled(t *testing.T, container string) {
	t.Helper()
	address := docker(t, "port", container, "80/tcp")
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}
	response, err := client.Get("http://" + address + "/generate_204")
	if err == nil {
		response.Body.Close()
		t.Fatalf("extra HTTP listener responded with %s", response.Status)
	}
}

func checkSTUN(t *testing.T, container string) {
	t.Helper()
	address := docker(t, "port", container, fmt.Sprintf("%d/udp", stunPort))
	conn, err := net.Dial("udp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for range 10 {
		id := stun.NewTxID()
		conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		if _, err = conn.Write(stun.Request(id)); err != nil {
			continue
		}
		var buffer [1024]byte
		var n int
		n, err = conn.Read(buffer[:])
		if err != nil {
			continue
		}
		gotID, mapped, err := stun.ParseResponse(buffer[:n])
		if err != nil || gotID != id || !mapped.IsValid() || mapped.Port() == 0 {
			t.Fatalf("invalid STUN binding response: transaction %v, address %v, error %v", gotID, mapped, err)
		}
		return
	}
	t.Fatalf("no STUN response from %s: %v", address, err)
}

func copyFile(t *testing.T, container, path string) []byte {
	t.Helper()
	dest := filepath.Join(t.TempDir(), filepath.Base(path))
	docker(t, "cp", container+":"+path, dest)
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func derpRegion(t *testing.T, name, address, pin string) *tailcfg.DERPRegion {
	t.Helper()
	endpoint, err := net.ResolveTCPAddr("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	return &tailcfg.DERPRegion{
		RegionID: 900, RegionCode: "test", Nodes: []*tailcfg.DERPNode{{
			Name: "test", RegionID: 900, HostName: name, CertName: pin,
			IPv4: endpoint.IP.String(), IPv6: "none", DERPPort: endpoint.Port,
		}},
	}
}

func derpClient(t *testing.T, region *tailcfg.DERPRegion, privateKey key.NodePrivate, roots *x509.CertPool) *derphttp.Client {
	t.Helper()
	client := derphttp.NewRegionClient(privateKey, t.Logf, netmon.NewStatic(), func() *tailcfg.DERPRegion { return region })
	if roots != nil {
		client.TLSConfig = &tls.Config{RootCAs: roots}
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func connect(t *testing.T, client *derphttp.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
}

func recv(client *derphttp.Client) (derp.ReceivedMessage, error) {
	timer := time.AfterFunc(5*time.Second, func() { client.Close() })
	defer timer.Stop()
	return client.Recv()
}

func receive(t *testing.T, client *derphttp.Client) derp.ReceivedMessage {
	t.Helper()
	message, err := recv(client)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func checkRelay(t *testing.T, region *tailcfg.DERPRegion) key.NodePublic {
	t.Helper()
	senderKey, receiverKey := key.NewNode(), key.NewNode()
	sender := derpClient(t, region, senderKey, nil)
	receiver := derpClient(t, region, receiverKey, nil)
	for _, client := range []*derphttp.Client{sender, receiver} {
		connect(t, client)
		if _, ok := receive(t, client).(derp.ServerInfoMessage); !ok {
			t.Fatal("expected a DERP server info frame")
		}
	}
	payload := []byte("relayed through derper")
	if err := sender.Send(receiverKey.Public(), payload); err != nil {
		t.Fatal(err)
	}
	message := receive(t, receiver)
	packet, ok := message.(derp.ReceivedPacket)
	if !ok || packet.Source != senderKey.Public() || !bytes.Equal(packet.Data, payload) {
		t.Fatalf("unexpected relay frame: %#v", message)
	}
	return sender.ServerPublicKey()
}

func checkLookup(t *testing.T, requests <-chan string, node key.NodePublic) {
	t.Helper()
	select {
	case got := <-requests:
		if got != node.String() {
			t.Errorf("LocalAPI looked up %s, want %s", got, node)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LocalAPI received no request")
	}
}

func issueCertificate(t *testing.T, dir, name string) *x509.CertPool {
	t.Helper()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("openssl", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("openssl %v: %v\n%s", args, err, out)
		}
	}
	run("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "1",
		"-subj", "/CN=Test CA", "-keyout", "ca.key", "-out", "ca.crt")
	run("req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
		"-subj", "/CN="+name, "-keyout", name+".key", "-out", "leaf.csr")
	if err := os.WriteFile(filepath.Join(dir, "leaf.ext"), []byte("subjectAltName=DNS:"+name+"\nextendedKeyUsage=serverAuth\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("x509", "-req", "-days", "1", "-in", "leaf.csr", "-extfile", "leaf.ext",
		"-CA", "ca.crt", "-CAkey", "ca.key", "-CAcreateserial", "-out", name+".crt")
	if err := os.Chmod(filepath.Join(dir, name+".key"), 0644); err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("could not load test CA")
	}
	return roots
}
