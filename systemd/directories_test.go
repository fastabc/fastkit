package systemd

import (
	"strings"
	"testing"
	"time"
)

func TestIndependentManagedDirectoriesAndPrimaryGroup(t *testing.T) {
	t.Parallel()
	s := ServiceSpec{Name: "sample", User: "alice", ExecStart: "/bin/true", StartTimeout: 125 * time.Millisecond, Dirs: ManagedDirs{State: ManagedDir{Name: "sample", Mode: "0700"}, Logs: ManagedDir{Name: "sample-logs"}}}
	body, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"TimeoutStartSec=125ms", "StateDirectory=sample", "StateDirectoryMode=0700", "LogsDirectory=sample-logs", "LogsDirectoryMode=0750"} {
		if !strings.Contains(body, "\n"+line+"\n") {
			t.Fatalf("missing %s", line)
		}
	}
	if strings.Contains(body, "\nGroup=") || strings.Contains(body, "\nConfigurationDirectory") {
		t.Fatal(body)
	}
	s.Group = "operators"
	s.Dirs.Configuration = ManagedDir{Name: "sample", Mode: "0755"}
	if body, err = Render(s); err != nil || !strings.Contains(body, "\nGroup=operators\n") || !strings.Contains(body, "ConfigurationDirectoryMode=0755\n") {
		t.Fatal(body, err)
	}
	for _, d := range []ManagedDir{{Mode: "0755"}, {Name: "../root"}, {Name: "a\nb"}, {Name: "a", Mode: "0778"}} {
		s.Dirs.State = d
		if err := s.Validate(); err == nil {
			t.Fatalf("accepted invalid dir: %+v", d)
		}
	}
	s.Dirs = ManagedDirs{}
	s.StartTimeout = time.Nanosecond
	if err := s.Validate(); err == nil {
		t.Fatal("sub-microsecond start timeout accepted")
	}
}

func TestParseCredentialBinding(t *testing.T) {
	t.Parallel()
	got, err := ParseCredentialBinding(" key : /etc/app/db:url ")
	if err != nil || got != (CredentialBinding{Name: "key", SourcePath: "/etc/app/db:url"}) {
		t.Fatal(got, err)
	}
	for _, raw := range []string{"key", "key:", "../k:/ok", "k:relative", "k:/a/../b", "k:/"} {
		if _, err := ParseCredentialBinding(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}
