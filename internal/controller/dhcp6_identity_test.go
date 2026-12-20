package controller

import (
	"fmt"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"os"
	"os/exec"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
)

func TestDhcp6DeploymentIdentity(t *testing.T) {
	server := &api.KeaDhcp6Server{}
	ha := &api.HAConfig{ThisServerName: "a", Mode: "hot-standby", Peers: []api.HAPeer{
		{Name: "a", Role: "primary", URL: "http://[2001:db8::1]:8000/"},
		{Name: "b", Role: "standby", URL: "http://[2001:db8::2]:8000/"},
	}}
	server.Spec.HighAvailability = ha
	check := func(want string) {
		t.Helper()
		_, _, err := renderDhcp6(kea.NewDhcp6ConfigRenderer(&server.Spec), server)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}
	check("")
	replicas := int32(2)
	server.Spec.Replicas = &replicas
	check("share this-server-name")
	replicas = 1
	check("")
	server.Spec.HighAvailability = nil
	check("")
}

func keaTestImage(family string) string {
	tag := os.Getenv("KEA_TEST_VERSION")
	if tag == "" {
		tag = "3.0.5"
	}
	return "docker.cloudsmith.io/isc/docker/kea-dhcp" + family + ":" + tag
}

func testStatusCommand() string {
	if health.Kea32OrLater(keaTestImage("6")) {
		return health.AuthStatus(9206)[2] + "\n"
	}
	return `wget -qO- --header 'Content-Type: application/json' --post-data='{"command":"status-get"}' http://127.0.0.1:9206/`
}
func testAuth(family string) string {
	if health.Kea32OrLater(keaTestImage(family)) {
		return health.InitAuth
	}
	return ""
}
func TestManagedDhcp6Pair(t *testing.T) {
	s := &api.KeaDhcp6Server{}
	s.Spec.Container.Image = keaTestImage("6")
	s.Name, s.Namespace, s.UID = "pair", testNamespaceDefault, "pair-uid"
	n := int32(2)
	s.Spec.Replicas = &n
	s.Spec.InterfacesConfig.Interfaces = []string{}
	s.Spec.Placement = &api.PodPlacement{Affinity: &core.Affinity{PodAntiAffinity: &core.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []core.PodAffinityTerm{{TopologyKey: "kubernetes.io/hostname"}},
	}}}
	s.Spec.HighAvailability = &api.HAConfig{Mode: "hot-standby", ThisServerName: "first", Peers: []api.HAPeer{
		{Name: "first", Role: "primary"}, {Name: "second", Role: "standby"},
	}}
	if _, _, err := planDhcp6HA(kea.NewDhcp6ConfigRenderer(&s.Spec), s); err == nil {
		t.Fatal("accepted ephemeral HA storage")
	}
	s.Spec.LeaseStorage = &api.LeaseStorage{Type: api.LeaseStorageClaimTemplate}
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).WithStatusSubresource(s).WithObjects(s).Build()
	r := &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(20)}
	for range 2 {
		if err := reconcileWith(r, s.Name); err != nil {
			t.Fatal(err)
		}
	}
	var sets apps.StatefulSetList
	if err := c.List(t.Context(), &sets); err != nil || len(sets.Items) != 1 {
		t.Fatalf("expected one StatefulSet: %v", err)
	}
	spec := sets.Items[0].Spec
	if len(spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatal("lost required anti-affinity")
	}
	if len(spec.VolumeClaimTemplates) != 1 || *spec.Replicas != 2 || spec.PodManagementPolicy != apps.ParallelPodManagement {
		t.Fatal("missing parallel peers or per-peer storage")
	}
	var configs core.ConfigMapList
	if err := c.List(t.Context(), &configs); err != nil || len(configs.Items) != 2 {
		t.Fatalf("expected two configurations: %v", err)
	}
	network := fmt.Sprintf("kea6-test-%d", os.Getpid())
	if os.Getenv("KEA_CONFIG_CHECK") == "1" {
		if out, err := exec.Command("podman", "network", "create", "--internal", network).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() {
			if err := exec.Command("podman", "network", "rm", network).Run(); err != nil {
				t.Error(err)
			}
		})
	}
	ids := map[string]bool{}
	for i, name := range []string{"first", "second"} {
		cfg := configs.Items[i].Data["kea-dhcp6.conf"]
		if !strings.Contains(strings.ReplaceAll(cfg, " ", ""), `"service-sockets-max-retries":15`) {
			t.Fatal("missing socket binding retries")
		}
		if os.Getenv("KEA_CONFIG_CHECK") == "1" {
			for j := range 2 {
				cfg = strings.ReplaceAll(cfg, fmt.Sprintf("pair-dhcp6-%d.pair-dhcp6-hl.%s.svc.cluster.local", j, s.Namespace), fmt.Sprintf("127.0.0.%d", j+1))
			}
			dir := t.TempDir()
			var previous string
			for range 2 {
				cmd := exec.Command("podman", "run", "--rm", "-i", "--network", network, "-v", dir+":/var/lib/kea:Z", "--entrypoint", "sh", keaTestImage("6"), "-ec", testAuth("6")+`
cat >/tmp/config.json
kea-dhcp6 -T /tmp/config.json
kea-dhcp6 -c /tmp/config.json &
pid=$!
sleep 2
kill -0 "$pid"
(`+testStatusCommand()+`) | grep -Eq '"result"[[:space:]]*:[[:space:]]*0'
test -s /var/lib/kea/kea-dhcp6-serverid
kill "$pid"
wait "$pid"
`)
				cmd.Stdin = strings.NewReader(cfg)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				id, err := os.ReadFile(dir + "/kea-dhcp6-serverid")
				if err != nil || len(id) == 0 || previous != "" && previous != string(id) {
					t.Fatalf("DUID not retained: %v", err)
				}
				previous = string(id)
			}
			if ids[previous] {
				t.Fatal("duplicate server DUID")
			}
			ids[previous] = true
		}
		if !strings.Contains(strings.ReplaceAll(cfg, " ", ""), `"this-server-name":"`+name+`"`) {
			t.Fatalf("missing identity %s in %s", name, configs.Items[i].Name)
		}
	}
}
