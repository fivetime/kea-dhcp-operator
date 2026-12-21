package controller

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

type pgLab struct{ network, db, ip, prefix string }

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
		tag = "3.0.5"
	}
	schema, err := exec.Command("git", "-C", os.Getenv("KEA_PG_SOURCE"), "show", "Kea-"+tag+":src/share/database/scripts/pgsql/dhcpdb_create.pgsql").Output()
	if err != nil {
		t.Fatal(err)
	}
	img := os.Getenv("KEA_PG_IMAGE")
	if img == "" {
		img = "docker.io/library/postgres:18-alpine"
	}
	db := labRun(t, nil, "run", "-d", "--network", network, "-e", "POSTGRES_PASSWORD=lab-fixture", img)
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
	for _, name := range []string{pgShared, "shared4", "shared6", "lease4_s1", "lease4_s2", "lease6_s1", "lease6_s2"} {
		sql("postgres", []byte("CREATE DATABASE "+name+";"))
		sql(name, schema)
		sql(name, []byte("GRANT ALL ON ALL TABLES IN SCHEMA public TO peer1,peer2; GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO peer1,peer2;"))
	}
	return &pgLab{network, db, ip, ip[:strings.LastIndexByte(ip, '.')+1]}
}

// Start both peers on an internal bridge, without host ports or a DHCP relay.
func (l *pgLab) check(t, group *testing.T, mode, family string, i int, cfg []byte) {

	name := pgShared
	if mode == "shared-per-peer-secret" {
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
	id := labRun(t, nil, "create", "-i", "--network", l.network, "--ip", ip, "--cap-add", "NET_RAW", "--entrypoint", "sh", container.Image, "-ec", "cat >/etc/kea/kea-"+component+".conf\n"+container.Command[2])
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
		tag = "3.0.5"
	}
	return "docker.cloudsmith.io/isc/docker/kea-dhcp" + family + ":" + tag
}
