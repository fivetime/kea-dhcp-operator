package controller

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
)

const (
	testAdminSecret = "admin-tls"
	testPeerSecret  = "peer-tls"
)

func TestDualTLSLab(t *testing.T) {
	if os.Getenv("KEA_MANAGEMENT_CHECK") != "1" {
		t.Skip("requires Podman and OpenSSL")
	}
	network := fmt.Sprintf("kea-dual-%d", os.Getpid())
	managementRun(t, "network", "create", "--internal", "--ipv6", network)
	t.Cleanup(func() { managementRun(t, "network", "rm", network) })
	gw := managementRun(t, "network", "inspect", "-f", "{{(index .Subnets 0).Gateway}}", network)
	prefix := gw[:strings.LastIndexByte(gw, '.')+1]
	dir := t.TempDir()
	issueTestCertificates(t, dir+"/tls", "IP:127.0.0.1")
	issueTestCertificates(t, dir+"/ha-tls", "IP:"+prefix+"11,IP:"+prefix+"12")
	for _, family := range []string{"4", "6"} {
		t.Run("dhcp"+family, func(t *testing.T) {
			image := keaTestImage(family)
			haPort, adminPort := int32(8000), int32(9443)
			cs := &api.ControlSocket{SocketType: api.SocketTypeHTTPS, SocketPort: &adminPort, SocketAddress: "127.0.0.1", TLSSecretName: testAdminSecret}
			ha := &api.HAConfig{Mode: dhcp6HotStandby, HTTPListenerPort: &haPort, TLS: &api.TLSConfig{SecretRef: core.LocalObjectReference{Name: testPeerSecret}}, Peers: []api.HAPeer{
				{Name: identityFirst, Role: testRolePrimary, URL: "https://" + prefix + "11:8000/"},
				{Name: identitySecond, Role: identityStandby, URL: "https://" + prefix + "12:8000/"},
			}}
			ids := make([]string, 0, len(ha.Peers))
			for i, peer := range ha.Peers {
				ha.ThisServerName = peer.Name
				var cfg []byte
				var err error
				if family == "4" {
					s := api.KeaDhcp4ServerSpec{HighAvailability: ha, ControlSocket: cs}
					s.Container.Image = image
					s.InterfacesConfig.Interfaces = []string{}
					cfg, err = kea.NewDhcp4ConfigRenderer(&s).RenderJSON()
				} else {
					s := api.KeaDhcp6ServerSpec{HighAvailability: ha, ControlSocket: cs}
					s.Container.Image = image
					s.InterfacesConfig.Interfaces = []string{}
					cfg, err = kea.NewDhcp6ConfigRenderer(&s).RenderJSON()
				}
				if err != nil {
					t.Fatal(err)
				}
				path := fmt.Sprintf("/peer%d.conf", i)
				if err := os.WriteFile(dir+path, cfg, 0600); err != nil {
					t.Fatal(err)
				}
				id := managementRun(t, "run", "-d", "--cap-add", "NET_RAW", "--network", network, "--ip", fmt.Sprintf("%s%d", prefix, 11+i), "-v", dir+":/etc/kea:ro,z", "--entrypoint", "sh", image, "-ec", managementAuth(image)+"exec /usr/sbin/kea-dhcp"+family+" -c /etc/kea"+path)
				ids = append(ids, id)
				t.Cleanup(func() {
					if t.Failed() {
						t.Log(managementRun(t, "logs", "--tail", "5", id))
					}
					managementRun(t, "rm", "-f", id)
				})
			}
			for _, id := range ids {
				checkDualTLS(t, id, dir)
			}
		})
	}
}

func checkDualTLS(t *testing.T, id, dir string) {
	t.Helper()
	pid := managementRun(t, "inspect", "-f", "{{.State.Pid}}", id)
	if pid == "0" {
		t.Fatal("Kea exited before TLS check")
	}
	query := func(cert string) ([]byte, error) {
		return queryManagement(pid, dir, cert)
	}
	deadline := time.Now().Add(35 * time.Second)
	for {
		out, err := query("/tls")
		status, e := health.Parse(out)
		if err == nil && e == nil && len(status.Args.HA) == 1 && status.Args.HA[0].Servers.Local.State == dhcp6HotStandby {
			break
		}
		if time.Now().After(deadline) || strings.Contains(string(out), "namespace") {
			t.Fatalf("no hot standby: %s", out)
		}
		time.Sleep(time.Second)
	}
	if _, err := query("/ha-tls"); err == nil {
		t.Fatal("management accepted a peer CA client")
	}
}

func TestHATLSWorkload(t *testing.T) {
	s := haDhcp4Server(2)
	ha := s.Spec.HighAvailability
	port, admin := int32(8000), int32(9443)
	ha.HTTPListenerPort = &port
	ha.TLS = &api.TLSConfig{SecretRef: core.LocalObjectReference{Name: testPeerSecret}}
	s.Spec.ControlSocket = &api.ControlSocket{SocketType: api.SocketTypeHTTPS, SocketPort: &admin, TLSSecretName: testAdminSecret}
	for i := range ha.Peers {
		ha.Peers[i].URL = ""
	}
	r, c := newDhcp4Reconciler(t, nil, s)
	if err := reconcileDhcp4(r); err != nil {
		t.Fatal(err)
	}
	var sets apps.StatefulSetList
	if err := c.List(t.Context(), &sets); err != nil || len(sets.Items) != 1 {
		t.Fatalf("expected StatefulSet: %v", err)
	}
	pod := sets.Items[0].Spec.Template.Spec
	secrets := map[string]string{}
	for _, v := range pod.Volumes {
		if v.Secret != nil {
			secrets[v.Name] = v.Secret.SecretName
		}
	}
	mounts := map[string]string{}
	for _, v := range pod.Containers[0].VolumeMounts {
		if v.ReadOnly {
			mounts[v.MountPath] = secrets[v.Name]
		}
	}
	if mounts["/etc/kea/tls"] != testAdminSecret || mounts["/etc/kea/ha-tls"] != testPeerSecret {
		t.Fatalf("wrong certificate mounts: %v", mounts)
	}
	fillPeerURLs(ha, s.Namespace, s.Name, testComponent4, port)
	for _, peer := range ha.Peers {
		if !strings.HasPrefix(peer.URL, "https://") {
			t.Fatal("plaintext URL")
		}
	}
	reject := func() {
		t.Helper()
		if _, _, _, err := renderDhcp4(kea.NewDhcp4ConfigRenderer(&s.Spec), s, 2, true); err == nil {
			t.Fatal("accepted unsafe HA TLS settings")
		}
	}
	off := false
	ha.TLS.CertRequired = &off
	reject()
	ha.TLS.CertRequired = nil
	ha.TLS.SecretRef.Name = s.Spec.ControlSocket.TLSSecretName
	reject()
	ha.TLS.SecretRef.Name = "other-ha-secret"
	ha.Peers[0].URL = "http://192.0.2.1:8000/"
	reject()
}

func queryManagement(pid, dir, cert string) ([]byte, error) {
	return exec.Command("nsenter", "-t", pid, "-n", "curl", "--noproxy", "*", "-fsS", "--max-time", "3", "--cacert", dir+"/tls/ca.crt", "--cert", dir+cert+"/client.crt", "--key", dir+cert+"/client.key", "-H", "Content-Type: application/json", "-d", `{"command":"status-get"}`, "https://127.0.0.1:9443/").CombinedOutput()
}
