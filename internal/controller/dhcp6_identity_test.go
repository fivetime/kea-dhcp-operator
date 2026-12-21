package controller

import (
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
)

const (
	identityFirst   = "first"
	identitySecond  = "second"
	identityStandby = "standby"
)

func TestDhcp6DeploymentIdentity(t *testing.T) {
	server := &api.KeaDhcp6Server{}
	ha := &api.HAConfig{ThisServerName: "a", Mode: dhcp6HotStandby, Peers: []api.HAPeer{
		{Name: "a", Role: testRolePrimary, URL: "http://[2001:db8::1]:8000/"},
		{Name: "b", Role: identityStandby, URL: "http://[2001:db8::2]:8000/"},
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
	replicas = 2
	server.Spec.HighAvailability = nil
	check("")
}

func TestDhcp6IdentityUpgrade(t *testing.T) {
	s := &api.KeaDhcp6Server{}
	s.Name, s.Namespace, s.UID = "identity", testNamespaceDefault, "test-uid"
	one := int32(1)
	s.Spec.Replicas = &one
	s.Spec.HighAvailability = &api.HAConfig{Mode: dhcp6HotStandby, ThisServerName: identityFirst, Peers: []api.HAPeer{
		{Name: identityFirst, Role: testRolePrimary, URL: "http://192.0.2.1:8000/"},
		{Name: identitySecond, Role: identityStandby, URL: "http://192.0.2.2:8000/"},
	}}
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).WithStatusSubresource(s).WithObjects(s).Build()
	r := &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
	if err := reconcileWith(r, s.Name); err != nil {
		t.Fatal(err)
	}
	snapshot := func() (apps.DeploymentSpec, map[string]string) {
		var deps apps.DeploymentList
		var cms core.ConfigMapList
		if err := c.List(t.Context(), &deps); err != nil || len(deps.Items) != 1 {
			t.Fatalf("expected one Deployment: %v", err)
		}
		if err := c.List(t.Context(), &cms); err != nil || len(cms.Items) != 1 {
			t.Fatalf("expected one ConfigMap: %v", err)
		}
		return deps.Items[0].Spec, cms.Items[0].Data
	}
	dep, cm := snapshot()
	key := types.NamespacedName{Name: s.Name, Namespace: s.Namespace}
	if err := c.Get(t.Context(), key, s); err != nil {
		t.Fatal(err)
	}
	*s.Spec.Replicas = 2
	s.Spec.HighAvailability.ThisServerName = identitySecond
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err := reconcileWith(r, s.Name); err == nil {
		t.Fatal("accepted duplicate identity")
	}
	after, data := snapshot()
	if !reflect.DeepEqual(dep, after) || !reflect.DeepEqual(cm, data) {
		t.Fatal("modified running configuration")
	}
	if err := c.Get(t.Context(), key, s); err != nil {
		t.Fatal(err)
	}
	condition := findCondition(s.Status.Conditions, api.ConditionTypeConfigValid)
	if condition == nil || condition.Status != string(core.ConditionFalse) || !strings.Contains(condition.Message, "ClaimTemplate") {
		t.Fatalf("unexpected status: %+v", condition)
	}
}

func TestManagedDhcp6Pair(t *testing.T) {
	s := &api.KeaDhcp6Server{}
	s.Name, s.Namespace, s.UID = "pair", testNamespaceDefault, "pair-uid"
	n := int32(2)
	s.Spec.Replicas = &n
	s.Spec.InterfacesConfig.Interfaces = []string{}
	s.Spec.Placement = &api.PodPlacement{Affinity: &core.Affinity{PodAntiAffinity: &core.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []core.PodAffinityTerm{{TopologyKey: "kubernetes.io/hostname"}},
	}}}
	s.Spec.HighAvailability = &api.HAConfig{Mode: dhcp6HotStandby, ThisServerName: identityFirst, Peers: []api.HAPeer{
		{Name: identityFirst, Role: testRolePrimary}, {Name: identitySecond, Role: identityStandby},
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
	checkMigrationGuard(t, r, s, &sets.Items[0])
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
	for i, name := range []string{identityFirst, identitySecond} {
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
				cmd := exec.Command("podman", "run", "--rm", "-i", "--network", network, "-v", dir+":/var/lib/kea:Z", "--entrypoint", "sh", "docker.cloudsmith.io/isc/docker/kea-dhcp6:3.0.2", "-ec", `
cat >/tmp/config.json
kea-dhcp6 -T /tmp/config.json
kea-dhcp6 -c /tmp/config.json &
pid=$!
sleep 2
kill -0 "$pid"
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

func checkMigrationGuard(t *testing.T, r *KeaDhcp6ServerReconciler, server *api.KeaDhcp6Server, original *apps.StatefulSet) {
	t.Helper()
	key := types.NamespacedName{Name: server.Name, Namespace: server.Namespace}
	for _, mutate := range []func(*api.KeaDhcp6Server){
		func(s *api.KeaDhcp6Server) { s.Spec.HighAvailability.Peers[1].Name = "replacement" },
		func(s *api.KeaDhcp6Server) { sc := "changed-storage-class"; s.Spec.LeaseStorage.StorageClassName = &sc },
		func(s *api.KeaDhcp6Server) { *s.Spec.Replicas = 1; s.Spec.LeaseStorage = nil },
	} {
		current := &api.KeaDhcp6Server{}
		if err := r.Get(t.Context(), key, current); err != nil {
			t.Fatal(err)
		}
		current.Spec = server.DeepCopy().Spec
		mutate(current)
		if err := r.Update(t.Context(), current); err != nil {
			t.Fatal(err)
		}
		if err := reconcileWith(r, server.Name); err == nil {
			t.Fatal("accepted unsafe migration")
		}
		if err := r.Get(t.Context(), key, current); err != nil {
			t.Fatal(err)
		}
		condition := findCondition(current.Status.Conditions, api.ConditionTypeConfigValid)
		if condition == nil || condition.Reason != "MigrationRequired" {
			t.Fatalf("unexpected condition: %+v", condition)
		}
		var sets apps.StatefulSetList
		var configs core.ConfigMapList
		if err := r.List(t.Context(), &sets); err != nil || len(sets.Items) != 1 || !reflect.DeepEqual(original.Spec, sets.Items[0].Spec) {
			t.Fatalf("workload changed: %v", err)
		}
		if err := r.List(t.Context(), &configs); err != nil || len(configs.Items) != 2 {
			t.Fatalf("unexpected config revision: %v", err)
		}
	}
}
