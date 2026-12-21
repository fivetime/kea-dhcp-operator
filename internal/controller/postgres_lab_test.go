package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

type pgLab struct {
	network, db, ip, prefix, relay, certs string
	peers                                 map[string][2]string
}

func labRun(t *testing.T, input []byte, args ...string) string {
	t.Helper()
	c := exec.Command("podman", args...)
	c.Stdin = bytes.NewReader(input)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("podman %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func startLab(t *testing.T, network string) *pgLab {
	tag := os.Getenv("KEA_TEST_VERSION")
	if tag == "" {
		tag = defaultLabTag
	}
	schema, err := exec.Command("git", "-C", os.Getenv("KEA_PG_SOURCE"), "show", "Kea-"+tag+":src/share/database/scripts/pgsql/dhcpdb_create.pgsql").Output()
	if err != nil {
		t.Fatal(err)
	}
	img := os.Getenv("KEA_PG_IMAGE")
	if img == "" {
		img = "docker.io/library/postgres:18-alpine"
	}
	subnet := labRun(t, nil, "network", "inspect", "-f", "{{(index .Subnets 0).Subnet}}", network)
	if !strings.HasSuffix(subnet, ".0/24") {
		t.Fatalf("expected /24, got %s", subnet)
	}
	db := labRun(t, nil, "run", "-d", "--network", network, "--mac-address", "02:00:00:00:aa:10", "--ip", strings.TrimSuffix(subnet, "0/24")+"10", "-e", "POSTGRES_PASSWORD=lab-fixture", img)
	t.Cleanup(func() { labRun(t, nil, "rm", "-fv", db) })
	ip := labRun(t, nil, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", db)
	if strings.Count(ip, ".") != 3 {
		t.Fatal("expected an IPv4 lab network")
	}
	labRun(t, nil, "exec", db, "sh", "-ec", "for i in $(seq 30); do pg_isready -h 127.0.0.1 -U postgres && exit 0; sleep 1; done; exit 1")
	sql := func(database string, data []byte) {
		labRun(t, data, "exec", "-i", db, "psql", "-q", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", database)
	}
	sql("postgres", []byte("CREATE ROLE peer1 LOGIN PASSWORD 'fixture1'; CREATE ROLE peer2 LOGIN PASSWORD 'fixture2';"))
	for _, name := range []string{"shared", "shared4", "shared6", "lease4_s1", "lease4_s2", "lease6_s1", "lease6_s2"} {
		sql("postgres", []byte("CREATE DATABASE "+name+";"))
		sql(name, schema)
		sql(name, []byte("GRANT ALL ON ALL TABLES IN SCHEMA public TO peer1,peer2; GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO peer1,peer2;"))
	}
	lab := &pgLab{network: network, db: db, ip: ip, prefix: ip[:strings.LastIndexByte(ip, '.')+1], peers: make(map[string][2]string)}
	if path := os.Getenv("KEA_SCAPY_PATH"); path != "" {
		lab.certs = t.TempDir()
		issueTestCertificates(t, lab.certs+"/tls", "IP:127.0.0.1")
		issueTestCertificates(t, lab.certs+"/ha-tls", fmt.Sprintf("IP:%[1]s11,IP:%[1]s12,IP:%[1]s21,IP:%[1]s22", lab.prefix))
		img := os.Getenv("KEA_RELAY_IMAGE")
		if img == "" {
			img = "docker.io/library/python:3.12-alpine"
		}
		lab.relay = labRun(t, nil, "run", "-d", "--network", network, "--ip", lab.prefix+"50", "-v", path+":/opt/scapy:ro", "-e", "PYTHONPATH=/opt/scapy", img, "sleep", "infinity")
		t.Cleanup(func() { labRun(t, nil, "rm", "-f", lab.relay) })
	}
	return lab
}

// Start both peers on an internal bridge, without host ports.
func (l *pgLab) check(t, group *testing.T, mode, family string, i int, cfg []byte) {

	name := pgShared
	if mode == pgSharedPeerSecret {
		name += family
	}
	if strings.HasPrefix(mode, "independent") {
		name = fmt.Sprintf("lease%s_s%d", family, i+1)
	}
	cfg = bytes.ReplaceAll(cfg, []byte("10.253.186.10"), []byte(l.ip))
	base := 11
	if family == "6" {
		base = 21
	}
	ip := fmt.Sprintf("%s%d", l.prefix, base+i)
	for j := range 2 {
		cfg = bytes.ReplaceAll(cfg, []byte(fmt.Sprintf("10.253.186.%d:", 11+j)), []byte(fmt.Sprintf("%s%d:", l.prefix, base+j)))
	}
	cfg = bytes.ReplaceAll(cfg, []byte(`"shared"`), []byte(`"`+name+`"`))
	cfg = bytes.ReplaceAll(cfg, []byte(`"lease_s`), []byte(`"lease`+family+`_s`))
	component := "dhcp" + family
	container := resources.BuildDeployment(resources.DeploymentParams{Component: component, Image: keaTestImage(family), Command: "/usr/sbin/kea-" + component, ConfigFileName: "kea-" + component + ".conf"}).Spec.Template.Spec.Containers[0]
	args := []string{"create", "-i"}
	if l.certs != "" {
		for _, name := range []string{"tls", "ha-tls"} {
			for _, file := range []string{"ca.crt", "tls.crt", "tls.key"} {
				rel := "/" + name + "/" + file
				args = append(args, "-v", l.certs+rel+":/etc/kea"+rel+":ro,z")
			}
		}
	}
	args = append(args, "--network", l.network, "--mac-address", fmt.Sprintf("02:00:00:00:aa:%02d", base+i), "--ip", ip, "--cap-add", "NET_RAW", "--entrypoint", "sh", container.Image, "-ec", "if [ ! -e /tmp/loaded ]; then cat >/etc/kea/kea-"+component+".conf; touch /tmp/loaded; fi\n"+container.Command[2])
	id := labRun(t, nil, args...)
	pair := l.peers[family]
	pair[i] = id
	l.peers[family] = pair
	group.Cleanup(func() { labRun(group, nil, "rm", "-f", id) })
	// Pass only fixture credentials to the temporary container.
	cmd := exec.Command("podman", "start", "-ai", id)
	cmd.Stdin = bytes.NewReader(cfg)
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	group.Cleanup(func() {
		_ = exec.Command("podman", "kill", id).Run()
		_ = cmd.Wait()
		if group.Failed() {
			group.Log(logs.String())
		}
	})
	time.Sleep(time.Second)
	for _, probe := range [][]string{container.StartupProbe.Exec.Command, container.ReadinessProbe.Exec.Command} {
		labRun(t, nil, append([]string{"exec", id}, probe...)...)
	}
	user := i + 1
	if mode == pgShared || mode == pgIndependentCommon {
		user = 1
	}
	count := labRun(t, nil, "exec", l.db, "psql", "-U", "postgres", "-Atc", fmt.Sprintf("SELECT count(*) FROM pg_stat_activity WHERE datname='%s' AND client_addr='%s' AND usename='peer%d'", name, ip, user))
	if family == "6" && i == 1 {
		total := labRun(t, nil, "exec", l.db, "psql", "-U", "postgres", "-Atc", "SELECT count(DISTINCT client_addr) FROM pg_stat_activity WHERE usename IN ('peer1','peer2')")
		if total != "4" {
			t.Fatalf("expected four active database clients, got %s", total)
		}
	}
	if count == "0" {
		t.Fatal("no PostgreSQL lease connections")
	}
}

func keaTestImage(family string) string {
	tag := os.Getenv("KEA_TEST_VERSION")
	if tag == "" {
		tag = defaultLabTag
	}
	return "docker.cloudsmith.io/isc/docker/kea-dhcp" + family + ":" + tag
}
func (l *pgLab) awaitState(t *testing.T, i int, want string) {
	t.Helper()
	for _, f := range []string{"4", "6"} {
		id := l.peers[f][i]
		pid := labRun(t, nil, "inspect", "-f", "{{.State.Pid}}", id)
		if pid == "0" {
			t.Fatal("Kea exited")
		}
		deadline := time.Now().Add(40 * time.Second)
		for {
			out, err := queryManagement(pid, l.certs, "/tls")
			status, e := health.Parse(out)
			if err == nil && e == nil && len(status.Args.HA) == 1 && status.Args.HA[0].Servers.Local.State == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("dhcp%s expected %s: %s", f, want, out)
			}
			time.Sleep(time.Second)
		}
	}
}

func (l *pgLab) exercise(t *testing.T, mode string) {
	script, err := os.ReadFile("testdata/relay.py")
	if err != nil {
		t.Fatal(err)
	}
	request := func(i int, phase string) map[string]string {
		id := l.peers["6"][i]
		addr := labRun(t, nil, "exec", id, "sh", "-ec", `ip -6 addr show dev eth0 | awk '/inet6 fe80/{split($2,a,"/");print a[1];exit}'`)
		if !strings.HasPrefix(addr, "fe80:") {
			t.Fatal("missing link-local address")
		}
		start := time.Now()
		out := labRun(t, script, "exec", "-i", l.relay, "python", "-", fmt.Sprintf("%s%d", l.prefix, 11+i), addr, phase)
		t.Log(phase, time.Since(start), out)
		var reply struct{ Leases map[string]string }
		if err := json.Unmarshal([]byte(out), &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Leases
	}
	l.awaitState(t, 0, dhcp6HotStandby)
	l.awaitState(t, 1, dhcp6HotStandby)
	initial := request(0, "initial")
	l.verify(t, mode, initial, initial)
	for _, pair := range l.peers {
		labRun(t, nil, "kill", pair[0])
	}
	l.awaitState(t, 1, "partner-down")
	both := request(1, "takeover")
	if strings.HasPrefix(mode, "independent") {
		l.verify(t, mode, initial, both)
	} else {
		l.verify(t, mode, both, both)
	}
	for _, pair := range l.peers {
		labRun(t, nil, "start", pair[0])
	}
	l.awaitState(t, 0, dhcp6HotStandby)
	l.awaitState(t, 1, dhcp6HotStandby)
	l.verify(t, mode, both, both)
	request(0, "restored")
	// Break every existing session, including idle connections, on the disposable database only.
	labRun(t, nil, "restart", "-t", "1", l.db)
	labRun(t, nil, "exec", l.db, "sh", "-ec", "for i in $(seq 30); do pg_isready -h 127.0.0.1 -U postgres && exit 0; sleep 1; done; exit 1")
	l.awaitState(t, 0, dhcp6HotStandby)

	l.awaitState(t, 1, dhcp6HotStandby)
	deadline := time.Now().Add(40 * time.Second)
	for {
		clients := labRun(t, nil, "exec", l.db, "psql", "-U", "postgres", "-Atc", "SELECT count(DISTINCT client_addr) FROM pg_stat_activity WHERE usename IN ('peer1','peer2')")
		if clients == "4" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected four reconnected clients, got %s", clients)
		}
		time.Sleep(time.Second)
	}
	l.awaitState(t, 0, dhcp6HotStandby)
	l.awaitState(t, 1, dhcp6HotStandby)
	request(0, "db-recovered")
	l.verify(t, mode, both, both)
}

func (l *pgLab) verify(t *testing.T, mode string, primary, standby map[string]string) {
	t.Helper()
	for _, f := range []string{"4", "6"} {
		for i, leases := range []map[string]string{primary, standby} {
			db := pgShared
			if strings.HasPrefix(mode, "independent") {
				db = fmt.Sprintf("lease%s_s%d", f, i+1)
			} else {
				if i == 1 {
					continue
				}
				if mode == pgSharedPeerSecret {
					db += f
				}
			}
			var expected []string
			for key, addr := range leases {
				if strings.HasPrefix(key, "v"+f+"-") {
					expected = append(expected, addr)
				}
			}
			sort.Strings(expected)
			col := "address"
			if f == "4" {
				col = "host('0.0.0.0'::inet + address)"
			}
			sql := "SELECT " + col + " FROM lease" + f + " WHERE expire>now() AND state=0 ORDER BY 1"
			got := labRun(t, nil, "exec", l.db, "psql", "-U", "postgres", "-d", db, "-Atc", sql)
			if len(expected) == 0 || strings.Join(expected, "\n") != got {
				t.Fatalf("%s lease%s expected %v got %q", db, f, expected, got)
			}
		}
	}
}

const defaultLabTag = "3.0.5"
