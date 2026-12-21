package controller

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	pgSharedPeerSecret  = "shared-per-peer-secret"
	pgShared            = "shared"
	pgIndependentCommon = "independent-common-secret"
)

func TestPeerPostgres(t *testing.T) {
	network := fmt.Sprintf("kea-pg-test-%d", os.Getpid())
	if os.Getenv("KEA_CONFIG_CHECK") == "1" {
		if out, err := exec.Command("podman", "network", "create", "--internal", "--ipv6", network).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() {
			if err := exec.Command("podman", "network", "rm", network).Run(); err != nil {
				t.Error(err)
			}
		})
	}
	var lab *pgLab
	if os.Getenv("KEA_PG_SOURCE") != "" {
		if os.Getenv("KEA_CONFIG_CHECK") != "1" {
			t.Fatal("KEA_PG_SOURCE requires KEA_CONFIG_CHECK=1")
		}
		lab = startLab(t, network)
	}
	s := &api.KeaDhcp6Server{}
	n := int32(2)
	s.Spec.Container.Image = keaTestImage("6")
	s.Spec.Replicas = &n
	s.Spec.InterfacesConfig.Interfaces = []string{testIfaceEth0}
	s.Spec.Subnet6 = []api.Subnet6{{ID: 1, Subnet: "2001:db8:1::/64", PDPools: []api.PDPool{{Prefix: "2001:db8:200::", PrefixLen: 48, DelegatedLen: 56}}}}
	s.Spec.LeaseStorage = &api.LeaseStorage{Type: api.LeaseStorageClaimTemplate}
	s.Spec.HighAvailability = &api.HAConfig{Mode: dhcp6HotStandby, ThisServerName: "s1", Peers: []api.HAPeer{
		{Name: "s1", Role: testRolePrimary, URL: "http://10.253.186.11:8000/"},
		{Name: "s2", Role: identityStandby, URL: "http://10.253.186.12:8000/"},
	}}
	db := &api.DatabaseConfig{Type: api.DatabaseTypePostgreSQL, Name: "lease_{peer}", Host: "10.253.186.10", CredentialsSecretRef: &core.LocalObjectReference{Name: "db-{peer}"}}
	s.Spec.LeaseDatabase = db
	c := fake.NewClientBuilder().Build()
	for i := 1; i <= 2; i++ {
		sec := &core.Secret{}
		sec.Namespace = "default"
		sec.Name = fmt.Sprintf("db-s%d", i)
		sec.Data = map[string][]byte{testKeyUsername: []byte(fmt.Sprintf("peer%d", i)), testKeyPassword: []byte(fmt.Sprintf("fixture%d", i))}
		if err := c.Create(t.Context(), sec); err != nil {
			t.Fatal(err)
		}
	}
	r := kea.NewDhcp6ConfigRenderer(&s.Spec)
	values, err := resolveCredentialValues(t.Context(), c, "default", dhcp6CredentialEnv(s, r))
	if err != nil {
		t.Fatal(err)
	}
	plan, storage, err := planDhcp6HA(r, s)
	if err != nil || storage.claim == nil {
		t.Fatalf("missing persistent DUID storage: %v", err)
	}
	for i, raw := range plan.configs {
		cfg, err := kea.SubstituteCredentials(raw, values)
		if err != nil || !bytes.Contains(cfg, []byte(fmt.Sprintf("lease_s%d", i+1))) || !bytes.Contains(cfg, []byte(fmt.Sprintf("fixture%d", i+1))) || bytes.Contains(cfg, []byte(fmt.Sprintf("fixture%d", 2-i))) {
			t.Fatalf("wrong peer configuration: %d", i)
		}
	}
	v4 := &api.KeaDhcp4Server{}
	v4.Spec.Container.Image = keaTestImage("4")
	v4.Spec.Replicas = &n
	v4.Spec.HighAvailability = s.Spec.HighAvailability
	v4.Spec.LeaseDatabase = db
	v4.Spec.InterfacesConfig.Interfaces = []string{testIfaceEth0}
	ha := s.Spec.HighAvailability
	if lab != nil && lab.relay != "" {
		enableLabTLS(ha, v4, s)
		delay, timeout, zero, tries := int32(1000), int32(3000), int32(0), int32(30)
		ha.HeartbeatDelay = &delay
		ha.MaxResponseDelay = &timeout
		ha.MaxUnackedClients = &zero
		db.MaxReconnectTries = &tries
		db.ReconnectWaitTime = &delay
		db.OnFail = "stop-retry-exit"
		v4.Spec.InterfacesConfig.DHCPSocketType = "udp"
		v4.Spec.Subnet4 = []api.Subnet4{{ID: 1, Subnet: lab.prefix + "0/24", Pools: []api.Pool4{{Pool: lab.prefix + "100 - " + lab.prefix + "150"}}}}
		s.Spec.Subnet6[0].Pools = []api.Pool6{{Pool: "2001:db8:1::100 - 2001:db8:1::150"}}
	}
	off := false
	ha.SyncLeases = &off
	if _, _, err := planDhcp6HA(r, s); err == nil {
		t.Fatal("disabled synchronization on independent databases")
	}
	ha.SyncLeases = nil
	db.Name = pgShared
	if _, _, err := planDhcp6HA(r, s); err == nil {
		t.Fatal("accepted shared lease database with default replication")
	}
	ha.SendLeaseUpdates = &off
	if _, _, err := planDhcp6HA(r, s); err == nil {
		t.Fatal("accepted partial replication settings")
	}
	for _, mode := range []string{pgShared, pgSharedPeerSecret, "independent", pgIndependentCommon} {
		ha.SyncLeases = &off
		db.CredentialsSecretRef.Name = "db-s1"
		if mode != pgShared && mode != pgIndependentCommon {
			db.CredentialsSecretRef.Name = "db-{peer}"
		}
		if strings.HasPrefix(mode, "independent") {
			db.Name = "lease_{peer}"
			ha.SyncLeases = nil
			ha.SendLeaseUpdates = nil
		}
		t.Run(mode, func(group *testing.T) {
			for _, family := range []string{"4", "6"} {
				group.Run("dhcp"+family, func(t *testing.T) {
					checkPostgresFamily(t, group, c, v4, s, mode, family, network, lab)
				})
			}
			if lab != nil && lab.relay != "" && !group.Failed() {
				lab.exercise(group, mode)
			}
		})
	}
}

func TestLiteralPostgresPreservesDhcp4Plan(t *testing.T) {
	for _, ref := range []*core.LocalObjectReference{nil, {Name: "lease-db"}} {
		server := haDhcp4Server(2)
		server.Spec.LeaseDatabase = &api.DatabaseConfig{Type: api.DatabaseTypePostgreSQL, Name: "existing", CredentialsSecretRef: ref}
		r := kea.NewDhcp4ConfigRenderer(&server.Spec)
		dhcp4CredentialEnv(server, r)
		before, err := planHAConfigs(r, server.Spec.HighAvailability, 2)
		if err != nil {
			t.Fatal(err)
		}
		after, _, _, err := renderDhcp4(r, server, 2, true)
		if err != nil || before.hash != after.hash {
			t.Fatalf("legacy plan changed: %v", err)
		}
	}
}

func checkPostgresFamily(t, group *testing.T, c client.Client, v4 *api.KeaDhcp4Server, s *api.KeaDhcp6Server, mode, family, network string, lab *pgLab) {
	t.Helper()
	n := *s.Spec.Replicas
	var env []core.EnvVar
	var names []string
	var p *haConfigPlan
	var err error
	if family == "4" {
		r4 := kea.NewDhcp4ConfigRenderer(&v4.Spec)
		env = dhcp4CredentialEnv(v4, r4)
		names = dhcp4SecretNames(v4)
		p, _, _, err = renderDhcp4(r4, v4, n, true)
	} else {
		r6 := kea.NewDhcp6ConfigRenderer(&s.Spec)
		env = dhcp6CredentialEnv(s, r6)
		names = dhcp6SecretNames(s)
		p, _, err = planDhcp6HA(r6, s)
	}
	if err != nil {
		t.Fatal(err)
	}
	expected := "db-s1,db-s2"
	if mode == pgShared || mode == pgIndependentCommon {
		expected = "db-s1"
	}
	if strings.Join(names, ",") != expected {
		t.Fatalf("wrong Secret watches %v", names)
	}
	values, err := resolveCredentialValues(t.Context(), c, "default", env)
	if err != nil {
		t.Fatal(err)
	}
	for i, raw := range p.configs {
		cfg, err := kea.SubstituteCredentials(raw, values)
		if err != nil {
			t.Fatal(err)
		}
		compact := strings.ReplaceAll(string(cfg), " ", "")
		secret := i + 1
		if mode == pgShared || mode == pgIndependentCommon {
			secret = 1
		}
		name := pgShared
		if strings.HasPrefix(mode, "independent") {
			name = fmt.Sprintf("lease_s%d", i+1)
		}
		if !strings.Contains(compact, `"name":"`+name+`"`) || !strings.Contains(compact, fmt.Sprintf("fixture%d", secret)) || strings.Contains(compact, fmt.Sprintf("fixture%d", 3-secret)) {
			t.Fatal("wrong database or credentials")
		}
		for _, flag := range []string{"send-lease-updates", "sync-leases"} {
			if strings.Contains(compact, `"`+flag+`":false`) != (!strings.HasPrefix(mode, "independent")) {
				t.Fatal(flag)
			}
		}
		if os.Getenv("KEA_CONFIG_CHECK") == "1" {
			if lab != nil {
				lab.check(t, group, mode, family, i, cfg)
				continue
			}
			binary := "kea-dhcp" + family
			cmd := exec.Command("podman", "run", "--rm", "-i", "--network", network, "--cap-add", "NET_RAW", "--entrypoint", "sh", keaTestImage(family), "-ec", "cat >/tmp/config.json\n"+binary+" -t /tmp/config.json")
			cmd.Stdin = bytes.NewReader(cfg)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		}
	}
}

func enableLabTLS(ha *api.HAConfig, v4 *api.KeaDhcp4Server, v6 *api.KeaDhcp6Server) {
	admin, peer := int32(9443), int32(8000)
	ha.HTTPListenerPort = &peer
	ha.TLS = &api.TLSConfig{SecretRef: core.LocalObjectReference{Name: testPeerSecret}}
	for i := range ha.Peers {
		ha.Peers[i].URL = strings.Replace(ha.Peers[i].URL, "http://", "https://", 1)
	}
	v4.Spec.ControlSocket = &api.ControlSocket{SocketType: api.SocketTypeHTTPS, SocketAddress: health.Address, SocketPort: &admin, TLSSecretName: testAdminSecret}
	v6.Spec.ControlSocket = v4.Spec.ControlSocket
}
