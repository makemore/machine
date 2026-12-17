package adapter

import (
	"strings"
	"testing"

	"github.com/makemore/machine/pkg/machinefile"
)

func TestSSHRunner_AcceptNewAndNoDevNull(t *testing.T) {
	t.Setenv("MACH_KNOWN_HOSTS", "")
	r := &SSHRunner{User: "root", IP: "203.0.113.10", KeyPath: "/tmp/id_ed25519"}

	for label, args := range map[string][]string{
		"ssh": r.sshArgs("echo hi"),
		"scp": r.scpArgs("/tmp/a", "/tmp/b"),
	} {
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "StrictHostKeyChecking=accept-new") {
			t.Errorf("%s args missing StrictHostKeyChecking=accept-new: %v", label, args)
		}
		if strings.Contains(joined, "StrictHostKeyChecking=no") {
			t.Errorf("%s args must not disable host key checking: %v", label, args)
		}
		if strings.Contains(joined, "UserKnownHostsFile=/dev/null") {
			t.Errorf("%s args must not discard known_hosts to /dev/null: %v", label, args)
		}
	}

	r.KnownHostsFile = "/tmp/custom_known_hosts"
	joined := strings.Join(r.sshArgs("echo hi"), " ")
	if !strings.Contains(joined, "UserKnownHostsFile=/tmp/custom_known_hosts") {
		t.Errorf("expected custom known_hosts option, got: %s", joined)
	}
}

func TestProvisionUsers_GitCredentialsViaStdinWith0600(t *testing.T) {
	secretPAT := "ghp_SUPERSECRET1234567890"
	mf := &machinefile.Machinefile{
		Users: []machinefile.UserSpec{
			{Username: "alice", PublicKey: "ssh-ed25519 AAAAC3Nza alice@host", GithubPAT: secretPAT},
		},
	}
	run := &mockRunner{}
	if err := provisionUsers(mf, run, "sudo "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	foundCredStdin := false
	for i, cmd := range run.commands {
		if strings.Contains(cmd, secretPAT) {
			t.Fatalf("GitHub PAT leaked into remote command argv: %q", cmd)
		}
		if strings.Contains(cmd, ".git-credentials") {
			if !strings.Contains(cmd, "umask 077") || !strings.Contains(cmd, "chmod 600") {
				t.Errorf(".git-credentials command must use umask 077 and chmod 600: %q", cmd)
			}
			if !strings.Contains(run.stdins[i], secretPAT) {
				t.Errorf("expected PAT to be passed via stdin, got stdin=%q", run.stdins[i])
			}
			foundCredStdin = true
		}
	}
	if !foundCredStdin {
		t.Fatal("expected .git-credentials write via ExecWithStdin")
	}
}

func TestCloneRepo_PATViaAskpassNotArgv(t *testing.T) {
	secretPAT := "ghp_CLONESECRET987654321"
	mf := &machinefile.Machinefile{
		Env: map[string]string{"GH_PAT": secretPAT},
	}
	spec := &machinefile.CloneSpec{
		Repo:   "https://github.com/org/private-repo.git",
		Dest:   "/opt/repo dir",
		Branch: "main",
		PATEnv: "GH_PAT",
	}
	run := &mockRunner{}
	if err := cloneRepo(spec, mf, run); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(run.commands) != 1 {
		t.Fatalf("expected 1 command, got %d", len(run.commands))
	}
	cmd := run.commands[0]
	if strings.Contains(cmd, secretPAT) {
		t.Fatalf("PAT leaked into git clone command argv: %q", cmd)
	}
	if !strings.Contains(cmd, "GIT_ASKPASS") || !strings.Contains(cmd, "umask 077") {
		t.Errorf("expected GIT_ASKPASS with umask 077, got: %q", cmd)
	}
	if !strings.Contains(cmd, "'/opt/repo dir'") {
		t.Errorf("expected shell-quoted destination, got: %q", cmd)
	}
	if strings.TrimSpace(run.stdins[0]) != secretPAT {
		t.Errorf("expected PAT via stdin, got %q", run.stdins[0])
	}

	// Reject git option injection via branch name starting with '-'
	badBranch := &machinefile.CloneSpec{Repo: "https://github.com/org/repo.git", Dest: "/opt/r", Branch: "--upload-pack=id"}
	if err := cloneRepo(badBranch, mf, &mockRunner{}); err == nil {
		t.Error("expected error for branch starting with '-'")
	}
}

func TestInstallPostgres_NoWeakDefaultsAndStdinSQL(t *testing.T) {
	mf := &machinefile.Machinefile{}
	run := &mockRunner{}
	if err := installPostgres(mf, run, "sudo "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var sawSQL, sawPgpass bool
	for i, cmd := range run.commands {
		if strings.Contains(cmd, "devuser") || strings.Contains(cmd, "devpass") {
			t.Fatalf("hardcoded weak default devuser/devpass found in command: %q", cmd)
		}
		if strings.Contains(run.stdins[i], "devuser") || strings.Contains(run.stdins[i], "devpass") {
			t.Fatalf("hardcoded weak default devuser/devpass found in stdin: %q", run.stdins[i])
		}
		if strings.Contains(cmd, "psql") {
			sawSQL = true
			if strings.Contains(cmd, "PASSWORD") {
				t.Errorf("postgres password must not appear in command argv: %q", cmd)
			}
			if !strings.Contains(run.stdins[i], "CREATE ROLE app WITH LOGIN PASSWORD") {
				t.Errorf("expected SQL in stdin, got: %q", run.stdins[i])
			}
		}
		if strings.Contains(cmd, "/root/.pgpass") {
			sawPgpass = true
			if !strings.Contains(cmd, "umask 077") || !strings.Contains(cmd, "chmod 600") {
				t.Errorf(".pgpass write must use umask 077 and chmod 600: %q", cmd)
			}
		}
	}
	if !sawSQL || !sawPgpass {
		t.Fatalf("expected both stdin psql execution and 0600 .pgpass write (sawSQL=%v, sawPgpass=%v)", sawSQL, sawPgpass)
	}

	// Reject SQL-injectable POSTGRES_USER
	badMF := &machinefile.Machinefile{Env: map[string]string{"POSTGRES_USER": "bob'; DROP TABLE x;--"}}
	if err := installPostgres(badMF, &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for invalid POSTGRES_USER")
	}
}

func TestInstallNodeJS_NoCurlPipeBash(t *testing.T) {
	run := &mockRunner{}
	if err := installNodeJS("nodejs-22", run, "sudo "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, cmd := range run.commands {
		if strings.Contains(cmd, "| bash") || strings.Contains(cmd, "| sudo bash") {
			t.Errorf("installNodeJS must not pipe curl to bash: %q", cmd)
		}
	}
	if !strings.Contains(run.commands[0], "signed-by=/etc/apt/keyrings/nodesource.gpg") {
		t.Errorf("expected signed NodeSource APT repo, got: %q", run.commands[0])
	}
	if err := installNodeJS("nodejs-22;id", &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for shell injection in nodejs version")
	}
}

func TestProvision_RejectsShellInjectionInMachinefileFields(t *testing.T) {
	if err := provisionUsers(&machinefile.Machinefile{
		Users: []machinefile.UserSpec{{Username: "alice;id", PublicKey: "ssh-ed25519 AAAA"}},
	}, &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for invalid username")
	}

	if err := provisionEnv(&machinefile.Machinefile{
		Env: map[string]string{"BAD KEY;id": "1"},
	}, &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for invalid env key")
	}

	if err := provisionSwap(&machinefile.Machinefile{Swap: "4G; rm -rf /"}, &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for invalid swap size")
	}

	if err := provisionSetup(&machinefile.Machinefile{
		Setup: []machinefile.Step{{Install: "git; id"}},
	}, &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for invalid apt package spec")
	}

	if err := provisionServices(&machinefile.Machinefile{
		Services: []machinefile.ServiceSpec{{Name: "../evil", Cmd: "/bin/true"}},
	}, &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for path-traversal service name")
	}

	if err := provisionConduit(&machinefile.Machinefile{
		Conduit: &machinefile.ConduitSpec{DeviceID: "dev1", DownloadURL: "http://insecure.example/conduitd"},
	}, &mockRunner{}, "sudo "); err == nil {
		t.Error("expected error for non-HTTPS conduit download URL")
	}
}

func TestGCPAdapter_CreateInstanceArgsHardened(t *testing.T) {
	g := NewGCPAdapter()
	mf := &machinefile.Machinefile{
		Name:      "dev-box",
		Region:    "us-central",
		Image:     "ubuntu",
		Resources: machinefile.Resources{CPU: 2, Memory: "8gb"},
	}
	args := g.createInstanceArgs(mf)
	joined := strings.Join(args, " ")
	required := []string{
		"--no-service-account",
		"--no-scopes",
		"--shielded-secure-boot",
		"--shielded-vtpm",
		"--shielded-integrity-monitoring",
		"--metadata=enable-oslogin=TRUE",
	}
	for _, flag := range required {
		if !strings.Contains(joined, flag) {
			t.Errorf("GCP createInstanceArgs missing required flag %q: %v", flag, args)
		}
	}
}

func TestAutounattendXML_NoHardcodedPasswordOrAutoLogon(t *testing.T) {
	raw := string(autounattendXML)
	if strings.Contains(raw, "<AutoLogon>") {
		t.Error("autounattend.xml must not enable AutoLogon")
	}
	if strings.Contains(raw, "<Value>User</Value>") || strings.Contains(raw, "<Name>User</Name>") {
		t.Error("autounattend.xml must not hardcode User/User credentials")
	}
	if !strings.Contains(raw, "{{.Username}}") || !strings.Contains(raw, "{{.Password}}") || !strings.Contains(raw, "{{.SSHPublicKey}}") {
		t.Error("autounattend.xml must use template placeholders for credentials and SSH key")
	}
	if !strings.Contains(raw, "-RemoteAddress 10.0.2.2") {
		t.Error("autounattend.xml must scope inbound SSH firewall rule to QEMU host gateway")
	}

	// Reject weak/missing inputs
	if _, err := renderAutounattendXML("machadmin", "short", "ssh-ed25519 AAAA"); err == nil {
		t.Error("expected error for short password")
	}
	if _, err := renderAutounattendXML("machadmin", "StrongPassw0rd123!", ""); err == nil {
		t.Error("expected error for missing SSH public key")
	}
	if _, err := renderAutounattendXML("bad<user>", "StrongPassw0rd123!", "ssh-ed25519 AAAA"); err == nil {
		t.Error("expected error for invalid username")
	}

	// Valid rendering with XML-special characters in password produces valid XML
	out, err := renderAutounattendXML("machadmin", "Str0ng&<Pass>\"123!", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA test@host")
	if err != nil {
		t.Fatalf("renderAutounattendXML failed: %v", err)
	}
	rendered := string(out)
	if strings.Contains(rendered, "{{.") {
		t.Error("rendered XML still has unresolved placeholders")
	}
	if !strings.Contains(rendered, "Str0ng&amp;&lt;Pass&gt;&#34;123!") {
		t.Errorf("expected XML-escaped password in rendered XML")
	}
}
