package controller

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

func TestManagementLab(t *testing.T) {
	if os.Getenv("KEA_MANAGEMENT_CHECK") != "1" {
		t.Skip("requires Podman and OpenSSL")
	}
	network := fmt.Sprintf("kea-mgmt-%d", os.Getpid())
	labRun(t, nil, "network", "create", "--internal", "--ipv6", network)
	t.Cleanup(func() { labRun(t, nil, "network", "rm", network) })
	for _, family := range []string{"4", "6"} {
		for _, tls := range []bool{false, true} {
			t.Run(fmt.Sprintf("dhcp%s/tls=%t", family, tls), func(t *testing.T) {
				dir, run := t.TempDir(), t.TempDir()
				image := keaTestImage(family)
				var cs *api.ControlSocket
				if tls {
					port := int32(9443)
					cs = &api.ControlSocket{SocketType: "https", SocketAddress: "127.0.0.1", SocketPort: &port, TLSSecretName: "test"}
					if err := os.Mkdir(dir+"/tls", 0700); err != nil {
						t.Fatal(err)
					}
					cert := func(args ...string) {
						cmd := exec.Command("openssl", args...)
						cmd.Dir = dir + "/tls"
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("%v: %s", err, out)
						}
					}
					cert("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=Lab", "-keyout", "ca.key", "-out", "ca.crt")
					for _, name := range []string{"tls", "client"} {
						cert("req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN="+name, "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", name+".key", "-out", name+".csr")
						cert("x509", "-req", "-days", "1", "-in", name+".csr", "-CA", "ca.crt", "-CAkey", "ca.key", "-CAcreateserial", "-copy_extensions", "copy", "-out", name+".crt")
					}
					if err := os.Remove(dir + "/tls/ca.key"); err != nil {
						t.Fatal(err)
					}
				}
				var cfg []byte
				var err error
				if family == "4" {
					s := api.KeaDhcp4ServerSpec{ControlSocket: cs}
					s.Container.Image = image
					s.InterfacesConfig.Interfaces = []string{}
					cfg, err = kea.NewDhcp4ConfigRenderer(&s).RenderJSON()
				} else {
					s := api.KeaDhcp6ServerSpec{ControlSocket: cs}
					s.Container.Image = image
					s.InterfacesConfig.Interfaces = []string{}
					cfg, err = kea.NewDhcp6ConfigRenderer(&s).RenderJSON()
				}
				if err != nil {
					t.Fatal(err)
				}
				binary := "kea-dhcp" + family
				if err = os.WriteFile(dir+"/"+binary+".conf", cfg, 0600); err != nil {
					t.Fatal(err)
				}
				id := labRun(t, nil, "run", "-d", "--network", network, "--cap-add", "NET_RAW", "-v", dir+":/etc/kea:ro,z", "-v", run+":/var/run/kea:z", "--entrypoint", "sh", image, "-ec", testAuth(family)+"exec /usr/sbin/"+binary+" -c /etc/kea/"+binary+".conf")
				t.Cleanup(func() {
					if t.Failed() {
						t.Log(labRun(t, nil, "logs", id))
					}
					labRun(t, nil, "rm", "-f", id)
				})
				time.Sleep(time.Second)
				if tls {
					pid := labRun(t, nil, "inspect", "-f", "{{.State.Pid}}", id)
					if pid == "0" {
						t.Fatal("Kea exited")
					}
					query := func(client bool) ([]byte, error) {
						args := []string{"-t", pid, "-n", "curl", "--noproxy", "*", "-fsS", "--max-time", "5", "--cacert", dir + "/tls/ca.crt", "-H", "Content-Type: application/json", "-d", `{"command":"status-get"}`, "https://127.0.0.1:9443/"}
						if client {
							args = append(args, "--cert", dir+"/tls/client.crt", "--key", dir+"/tls/client.key")
						}
						return exec.Command("nsenter", args...).CombinedOutput()
					}
					if out, err := query(true); err != nil || !strings.Contains(string(out), `"result": 0`) {
						t.Fatalf("mTLS: %v %s", err, out)
					}
					if _, err := query(false); err == nil {
						t.Fatal("accepted anonymous request")
					}
					return
				}
				agent := labRun(t, nil, "create", "--network", "container:"+id, "--pid", "container:"+id, "-v", dir+":/etc/kea:ro,z", "-v", run+":/var/run/kea:ro,z", "--entrypoint", "/usr/bin/stork-agent", resources.DefaultStorkAgentImage, "--listen-prometheus-only", "--prometheus-kea-exporter-address=127.0.0.1", "--prometheus-kea-exporter-port=9547")
				t.Cleanup(func() {
					if t.Failed() {
						t.Log(labRun(t, nil, "logs", agent))
					}
					labRun(t, nil, "rm", "-f", agent)
				})
				labRun(t, nil, "start", agent)
				for range 12 {
					time.Sleep(time.Second)
					out, _ := exec.Command("podman", "exec", id, "wget", "-qO-", "http://127.0.0.1:9547/metrics").Output()
					if strings.Contains(string(out), "monitored_dhcp"+family+"_daemons_total 1") {
						return
					}
				}
				t.Fatal("no monitored daemon")
			})
		}
	}
}

func TestManagementTLSValidation(t *testing.T) {
	port := int32(9443)
	cs := &api.ControlSocket{SocketType: "https", SocketPort: &port}
	s := &api.KeaDhcp4Server{Spec: api.KeaDhcp4ServerSpec{ControlSocket: cs}}
	render := func() error { _, err := kea.NewDhcp4ConfigRenderer(&s.Spec).RenderJSON(); return err }
	if render() == nil {
		t.Fatal("accepted HTTPS without a certificate Secret")
	}
	cs.TLSSecretName = "management"
	if err := render(); err != nil {
		t.Fatal(err)
	}
	params := (&KeaDhcp4ServerReconciler{}).resolveDhcp4PodParams(s)
	if params.tlsSecretName != "management" {
		t.Fatal("missing management TLS volume")
	}
	s.Spec.HighAvailability = &api.HAConfig{TLS: &api.TLSConfig{}}
	if render() == nil {
		t.Fatal("accepted competing TLS mounts")
	}
	s.Spec.HighAvailability = nil
	cs.SocketType = "http"
	if render() == nil {
		t.Fatal("silently downgraded HTTPS")
	}
}
