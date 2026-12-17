package adapter

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/makemore/machine/pkg/machinefile"
)

var (
	reUsername    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	reEnvKey      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reServiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)
	reSwapSize    = regexp.MustCompile(`^[0-9]+[GMK]?$`)
	reAptPkg      = regexp.MustCompile(`^[a-z0-9][a-z0-9.+:-]*$`)
	rePGIdent     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)
	reNodeMajor   = regexp.MustCompile(`^[0-9]{1,3}$`)
	reSHA256      = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// shellQuote wraps s in POSIX single quotes so it cannot be interpreted by a remote shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func validUsername(name string) bool    { return reUsername.MatchString(name) }
func validEnvKey(key string) bool       { return reEnvKey.MatchString(key) }
func validServiceName(name string) bool { return reServiceName.MatchString(name) }
func validSwapSize(size string) bool    { return reSwapSize.MatchString(size) }
func validPGIdent(ident string) bool    { return rePGIdent.MatchString(ident) }
func validNodeMajor(ver string) bool    { return reNodeMajor.MatchString(ver) }
func validSHA256(sum string) bool       { return reSHA256.MatchString(sum) }

func hasControlOrNewline(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validAptPackages(packages string) bool {
	fields := strings.Fields(packages)
	if len(fields) == 0 {
		return false
	}
	for _, pkg := range fields {
		if !reAptPkg.MatchString(pkg) {
			return false
		}
	}
	return true
}

func generateRandomSecret(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating random secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// sshExec is kept for backward compat — wraps SSHRunner
func sshExec(user, ip, command string) error {
	return (&SSHRunner{User: user, IP: ip}).Exec(command)
}

// scpFile is kept for backward compat — wraps SSHRunner
func scpFile(user, ip, localPath, remotePath string) error {
	return (&SSHRunner{User: user, IP: ip}).CopyFile(localPath, remotePath)
}

// sshPrivateKeyPath derives the private key path from the public key path.
// e.g. "/builder/home/.ssh/id_ed25519.pub" → "/builder/home/.ssh/id_ed25519"
func sshPrivateKeyPath(pubKeyPath string) string {
	if pubKeyPath == "" {
		return ""
	}
	return strings.TrimSuffix(pubKeyPath, ".pub")
}

// waitForApt returns a command prefix that waits for apt locks.
// Uses lsof as a fallback when fuser isn't available, and also waits
// for unattended-upgrades / dpkg to finish (common on fresh VMs).
func waitForApt(sudo string) string {
	return fmt.Sprintf(
		`echo "Waiting for apt locks..." && `+
			`while %sfuser /var/lib/dpkg/lock-frontend >/dev/null 2>&1 || `+
			`%sfuser /var/lib/apt/lists/lock >/dev/null 2>&1 || `+
			`%sfuser /var/cache/apt/archives/lock >/dev/null 2>&1 || `+
			`%slsof /var/lib/dpkg/lock-frontend >/dev/null 2>&1; do `+
			`echo "  apt locked, waiting..."; sleep 5; done && `+
			`echo "apt locks clear"`,
		sudo, sudo, sudo, sudo)
}

// aptInstall returns a command to install packages via apt.
// Safe Debian package names are emitted directly; any unexpected token is shell-quoted.
func aptInstall(sudo, packages string) string {
	fields := strings.Fields(packages)
	safe := make([]string, 0, len(fields))
	for _, pkg := range fields {
		if reAptPkg.MatchString(pkg) {
			safe = append(safe, pkg)
		} else {
			safe = append(safe, shellQuote(pkg))
		}
	}
	return fmt.Sprintf("%s && %sapt-get update -qq && %sDEBIAN_FRONTEND=noninteractive apt-get install -y -- %s",
		waitForApt(sudo), sudo, sudo, strings.Join(safe, " "))
}

// provisionCloud runs the full provisioning pipeline on a cloud VM via SSH
func provisionCloud(mf *machinefile.Machinefile, user, ip string, useSudo bool) error {
	run := &SSHRunner{User: user, IP: ip, KeyPath: sshPrivateKeyPath(mf.SSHKey)}
	return provisionAll(mf, run, ip, useSudo)
}

// provisionAll runs the full provisioning pipeline using the given runner
func provisionAll(mf *machinefile.Machinefile, run CommandRunner, ip string, useSudo bool) error {
	sudo := ""
	if useSudo {
		sudo = "sudo "
	}

	if err := provisionEnv(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionUsers(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionSwap(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionHarden(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionSetup(mf, run, sudo); err != nil {
		return err
	}
	if err := finalizeUsers(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionServices(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionConduit(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionReverseProxy(mf, run, sudo); err != nil {
		return err
	}
	if err := provisionMOTD(mf, run, ip, sudo); err != nil {
		return err
	}
	return nil
}

// provisionEnv injects environment variables
func provisionEnv(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if len(mf.Env) == 0 {
		return nil
	}
	fmt.Printf("   🔧 Setting %d environment variable(s)...\n", len(mf.Env))
	keys := make([]string, 0, len(mf.Env))
	for k := range mf.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var lines []string
	for _, k := range keys {
		if !validEnvKey(k) {
			return fmt.Errorf("invalid environment variable name: %q", k)
		}
		v := mf.Env[k]
		if hasControlOrNewline(v) {
			return fmt.Errorf("environment variable %q contains invalid control/newline characters", k)
		}
		entry := fmt.Sprintf("export %s=%s", k, shellQuote(v))
		lines = append(lines, fmt.Sprintf("printf '%%s\\n' %s | %stee -a /etc/environment > /dev/null", shellQuote(entry), sudo))
	}
	return run.Exec(strings.Join(lines, " && "))
}

// hasDockerInstall checks if docker is in the setup steps
func hasDockerInstall(mf *machinefile.Machinefile) bool {
	for _, step := range mf.Setup {
		if step.Install == "docker" {
			return true
		}
	}
	return false
}

// provisionUsers creates user accounts with SSH, sudo, git credentials
func provisionUsers(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if len(mf.Users) == 0 {
		return nil
	}
	fmt.Printf("   👤 Creating %d user(s)...\n", len(mf.Users))
	for _, u := range mf.Users {
		if !validUsername(u.Username) {
			return fmt.Errorf("invalid username: %q", u.Username)
		}
		shell := u.Shell
		if shell == "" {
			shell = "/bin/bash"
		}
		if hasControlOrNewline(shell) || !strings.HasPrefix(shell, "/") {
			return fmt.Errorf("invalid shell for user %q", u.Username)
		}
		if hasControlOrNewline(u.PublicKey) {
			return fmt.Errorf("invalid public key for user %q", u.Username)
		}
		if hasControlOrNewline(u.GithubPAT) {
			return fmt.Errorf("invalid GitHub PAT for user %q", u.Username)
		}

		qUser := shellQuote(u.Username)
		qShell := shellQuote(shell)
		homeDir := "/home/" + u.Username
		qHome := shellQuote(homeDir)
		qSSHDir := shellQuote(homeDir + "/.ssh")
		qAuthKeys := shellQuote(homeDir + "/.ssh/authorized_keys")
		sudoEnabled := u.Sudo == nil || *u.Sudo

		var cmds []string
		// Create user if not exists, or update shell if already exists
		cmds = append(cmds, fmt.Sprintf("id -u %s >/dev/null 2>&1 && %susermod -s %s %s || %suseradd -m -s %s %s",
			qUser, sudo, qShell, qUser, sudo, qShell, qUser))
		// Ensure home directory exists (for pre-existing users like Lima default)
		cmds = append(cmds, fmt.Sprintf("%smkdir -p %s", sudo, qHome))
		if sudoEnabled {
			sudoersFile := shellQuote("/etc/sudoers.d/" + u.Username)
			sudoersRule := shellQuote(fmt.Sprintf("%s ALL=(ALL) NOPASSWD:ALL", u.Username))
			cmds = append(cmds, fmt.Sprintf("%susermod -aG sudo %s", sudo, qUser))
			cmds = append(cmds, fmt.Sprintf("printf '%%s\\n' %s | %stee %s > /dev/null && %schmod 440 %s",
				sudoersRule, sudo, sudoersFile, sudo, sudoersFile))
		}
		cmds = append(cmds, fmt.Sprintf("%smkdir -p %s", sudo, qSSHDir))
		cmds = append(cmds, fmt.Sprintf("printf '%%s\\n' %s | %stee %s > /dev/null",
			shellQuote(u.PublicKey), sudo, qAuthKeys))
		cmds = append(cmds, fmt.Sprintf("%schmod 700 %s && %schmod 600 %s", sudo, qSSHDir, sudo, qAuthKeys))
		cmds = append(cmds, fmt.Sprintf("%schown -R %s:%s %s", sudo, qUser, qUser, qHome))

		if err := run.Exec(strings.Join(cmds, " && ")); err != nil {
			return fmt.Errorf("creating user %s: %w", u.Username, err)
		}

		if u.GithubPAT != "" {
			// Write .git-credentials via stdin with umask 077 / mode 0600 so the PAT never appears in argv.
			credPath := shellQuote(homeDir + "/.git-credentials")
			credCmd := fmt.Sprintf(
				"%ssh -c 'umask 077 && cat > \"$1\" && chmod 600 \"$1\" && chown \"$2:$2\" \"$1\"' _ %s %s && %ssu - %s -c 'git config --global credential.helper store'",
				sudo, credPath, qUser, sudo, qUser)
			credLine := fmt.Sprintf("https://%s:%s@github.com\n", u.Username, u.GithubPAT)
			if err := run.ExecWithStdin(credCmd, credLine); err != nil {
				return fmt.Errorf("configuring git credentials for user %s: %w", u.Username, err)
			}
		}
		fmt.Printf("   ✅ User '%s' created\n", u.Username)
	}
	return nil
}

// finalizeUsers runs after setup to copy oh-my-zsh, add docker group, etc.
// These steps depend on software installed during provisionSetup.
func finalizeUsers(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if len(mf.Users) == 0 {
		return nil
	}
	dockerInstalled := hasDockerInstall(mf)
	for _, u := range mf.Users {
		if !validUsername(u.Username) {
			return fmt.Errorf("invalid username: %q", u.Username)
		}
		qUser := shellQuote(u.Username)
		qOmz := shellQuote("/home/" + u.Username + "/.oh-my-zsh")
		qZshrc := shellQuote("/home/" + u.Username + "/.zshrc")

		var cmds []string
		shell := u.Shell
		if shell == "" {
			shell = "/bin/bash"
		}

		// Add to docker group now that docker is installed
		if dockerInstalled {
			cmds = append(cmds, fmt.Sprintf("getent group docker >/dev/null 2>&1 && %susermod -aG docker %s || true", sudo, qUser))
		}

		// Copy oh-my-zsh to user home now that setup has installed it
		if shell == "/bin/zsh" {
			cmds = append(cmds, fmt.Sprintf(
				"if [ -d /root/.oh-my-zsh ] && [ ! -d %s ]; then "+
					"%scp -r /root/.oh-my-zsh %s && "+
					"%scp /root/.zshrc %s 2>/dev/null || true && "+
					"%schown -R %s:%s %s %s 2>/dev/null || true; "+
					"fi",
				qOmz, sudo, qOmz, sudo, qZshrc,
				sudo, qUser, qUser, qOmz, qZshrc))
		}

		if len(cmds) > 0 {
			if err := run.Exec(strings.Join(cmds, " && ")); err != nil {
				return fmt.Errorf("finalizing user %s: %w", u.Username, err)
			}
		}
	}
	return nil
}

// provisionSwap creates a swap file
func provisionSwap(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if mf.Swap == "" {
		return nil
	}
	fmt.Printf("   💾 Setting up %s swap...\n", mf.Swap)
	size := strings.ToUpper(strings.TrimSpace(mf.Swap))
	size = strings.ReplaceAll(size, "GB", "G")
	size = strings.ReplaceAll(size, "MB", "M")
	if !validSwapSize(size) {
		return fmt.Errorf("invalid swap size: %q", mf.Swap)
	}

	cmd := fmt.Sprintf(`if [ -f /swapfile ]; then echo 'Swap already exists'; else %sfallocate -l %s /swapfile && %schmod 600 /swapfile && %smkswap /swapfile && %sswapon /swapfile && echo '/swapfile none swap sw 0 0' | %stee -a /etc/fstab > /dev/null && %ssysctl vm.swappiness=10 && echo 'vm.swappiness=10' | %stee -a /etc/sysctl.conf > /dev/null && echo 'Swap created'; fi`,
		sudo, shellQuote(size), sudo, sudo, sudo, sudo, sudo, sudo)
	return run.Exec(cmd)
}

// provisionHarden locks down the VM
func provisionHarden(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if !mf.Harden {
		return nil
	}
	fmt.Printf("   🔒 Hardening VM...\n")

	fmt.Printf("   🔒 SSH hardening...\n")
	sshCmd := fmt.Sprintf(`%ssed -i 's/^#*PermitRootLogin.*/PermitRootLogin prohibit-password/' /etc/ssh/sshd_config && %ssed -i 's/^#*PasswordAuthentication.*/PasswordAuthentication no/' /etc/ssh/sshd_config && %ssed -i 's/^#*MaxAuthTries.*/MaxAuthTries 3/' /etc/ssh/sshd_config && (%ssystemctl restart sshd 2>/dev/null || %ssystemctl restart ssh)`,
		sudo, sudo, sudo, sudo, sudo)
	if err := run.Exec(sshCmd); err != nil {
		return fmt.Errorf("SSH hardening: %w", err)
	}

	fmt.Printf("   🔒 Installing fail2ban...\n")
	f2bCmd := aptInstall(sudo, "fail2ban")
	f2bCmd += fmt.Sprintf(` && echo '[sshd]
enabled = true
port = ssh
filter = sshd
logpath = /var/log/auth.log
maxretry = 3
bantime = 86400
findtime = 600' | %stee /etc/fail2ban/jail.local > /dev/null && %ssystemctl enable fail2ban && %ssystemctl restart fail2ban`, sudo, sudo, sudo)
	if err := run.Exec(f2bCmd); err != nil {
		return fmt.Errorf("fail2ban: %w", err)
	}

	fmt.Printf("   🔒 Configuring UFW...\n")
	ufwCmd := aptInstall(sudo, "ufw")
	ufwCmd += fmt.Sprintf(" && %sufw default deny incoming && %sufw default allow outgoing && %sufw allow 22/tcp", sudo, sudo, sudo)
	for _, port := range mf.Expose {
		if port < 1 || port > 65535 {
			return fmt.Errorf("invalid expose port: %d", port)
		}
		ufwCmd += fmt.Sprintf(" && %sufw allow %d/tcp", sudo, port)
	}
	ufwCmd += fmt.Sprintf(" && echo 'y' | %sufw enable", sudo)
	if err := run.Exec(ufwCmd); err != nil {
		return fmt.Errorf("UFW: %w", err)
	}

	fmt.Printf("   🔒 Enabling unattended upgrades...\n")
	upgradeCmd := aptInstall(sudo, "unattended-upgrades")
	upgradeCmd += fmt.Sprintf(` && echo 'APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";' | %stee /etc/apt/apt.conf.d/20auto-upgrades > /dev/null`, sudo)
	if err := run.Exec(upgradeCmd); err != nil {
		return fmt.Errorf("unattended upgrades: %w", err)
	}

	fmt.Printf("   ✅ VM hardened\n")
	return nil
}

// collectUsernames returns all usernames from users: and ssh_keys:
func collectUsernames(mf *machinefile.Machinefile) []string {
	var names []string
	for _, u := range mf.Users {
		names = append(names, u.Username)
	}
	for _, k := range mf.SSHKeys {
		names = append(names, k.Username)
	}
	return names
}

// installDocker installs Docker Engine from Docker's official signed APT repository (no curl | bash).
func installDocker(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	fmt.Printf("   🐳 Installing Docker...\n")
	cmd := fmt.Sprintf(
		`%s && `+
			`%sinstall -m 0755 -d /etc/apt/keyrings && `+
			`. /etc/os-release && `+
			`%scurl -fsSL --proto '=https' --tlsv1.2 "https://download.docker.com/linux/${ID}/gpg" -o /etc/apt/keyrings/docker.asc && `+
			`%schmod a+r /etc/apt/keyrings/docker.asc && `+
			`printf 'deb [arch=%%s signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/%%s %%s stable\n' "$(dpkg --print-architecture)" "${ID}" "${VERSION_CODENAME}" | %stee /etc/apt/sources.list.d/docker.list > /dev/null && `+
			`%s`,
		aptInstall(sudo, "ca-certificates curl gnupg"),
		sudo, sudo, sudo, sudo,
		aptInstall(sudo, "docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin"))
	if err := run.Exec(cmd); err != nil {
		return fmt.Errorf("installing Docker: %w", err)
	}
	for _, u := range collectUsernames(mf) {
		if !validUsername(u) {
			return fmt.Errorf("invalid username: %q", u)
		}
		run.Exec(fmt.Sprintf("%susermod -aG docker %s", sudo, shellQuote(u)))
	}
	run.Exec(fmt.Sprintf("%ssystemctl enable docker && %ssystemctl start docker", sudo, sudo))
	return nil
}

// installPostgres installs PostgreSQL and creates a user/db without hardcoded weak credentials.
func installPostgres(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	fmt.Printf("   🐘 Installing PostgreSQL...\n")
	if err := run.Exec(aptInstall(sudo, "postgresql postgresql-contrib libpq-dev")); err != nil {
		return fmt.Errorf("installing PostgreSQL: %w", err)
	}
	pgUser := "app"
	pgPass := ""
	pgDB := "appdb"
	if v, ok := mf.Env["POSTGRES_USER"]; ok && v != "" {
		pgUser = v
	}
	if v, ok := mf.Env["POSTGRES_PASSWORD"]; ok && v != "" {
		pgPass = v
	}
	if v, ok := mf.Env["POSTGRES_DB"]; ok && v != "" {
		pgDB = v
	}
	if !validPGIdent(pgUser) {
		return fmt.Errorf("invalid POSTGRES_USER identifier: %q", pgUser)
	}
	if !validPGIdent(pgDB) {
		return fmt.Errorf("invalid POSTGRES_DB identifier: %q", pgDB)
	}
	generatedPass := false
	if pgPass == "" {
		var err error
		pgPass, err = generateRandomSecret(24)
		if err != nil {
			return err
		}
		generatedPass = true
	}
	if hasControlOrNewline(pgPass) {
		return fmt.Errorf("POSTGRES_PASSWORD contains invalid control/newline characters")
	}

	// Pass SQL over stdin so the password never appears in remote command argv or ps output.
	sqlPass := strings.ReplaceAll(pgPass, "'", "''")
	sqlScript := fmt.Sprintf(
		"DO $$\nBEGIN\n"+
			"  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN\n"+
			"    CREATE ROLE %s WITH LOGIN PASSWORD '%s' CREATEDB;\n"+
			"  END IF;\n"+
			"END $$;\n"+
			"SELECT 'CREATE DATABASE %s OWNER %s' WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = '%s')\\gexec\n",
		pgUser, pgUser, sqlPass, pgDB, pgUser, pgDB)

	pgCmd := fmt.Sprintf("%ssu - postgres -c 'psql -v ON_ERROR_STOP=1'", sudo)
	if err := run.ExecWithStdin(pgCmd, sqlScript); err != nil {
		fmt.Printf("   ⚠️  Postgres user/db setup failed (may already exist): %v\n", err)
	}
	if generatedPass {
		// Persist generated credentials with mode 0600 on the VM without printing them.
		pgpassCmd := fmt.Sprintf("%ssh -c 'umask 077 && cat > /root/.pgpass && chmod 600 /root/.pgpass'", sudo)
		pgpassLine := fmt.Sprintf("localhost:5432:%s:%s:%s\n", pgDB, pgUser, pgPass)
		if err := run.ExecWithStdin(pgpassCmd, pgpassLine); err != nil {
			return fmt.Errorf("storing generated postgres credentials: %w", err)
		}
		fmt.Printf("   🔑 Generated random PostgreSQL password for user '%s' (saved to /root/.pgpass, mode 0600)\n", pgUser)
	}
	return nil
}

// installNodeJS installs Node.js via NodeSource's official signed APT repository (no curl | bash).
func installNodeJS(version string, run CommandRunner, sudo string) error {
	ver := "22"
	if strings.Contains(version, "-") {
		parts := strings.SplitN(version, "-", 2)
		if len(parts) == 2 && parts[1] != "" {
			if parts[1] == "lts" {
				ver = "22"
			} else {
				ver = parts[1]
			}
		}
	}
	if !validNodeMajor(ver) {
		return fmt.Errorf("invalid Node.js version: %q", version)
	}
	fmt.Printf("   📦 Installing Node.js %s...\n", ver)

	cmd := fmt.Sprintf(
		`%s && `+
			`%sinstall -m 0755 -d /etc/apt/keyrings && `+
			`curl -fsSL --proto '=https' --tlsv1.2 https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key | %sgpg --dearmor --yes -o /etc/apt/keyrings/nodesource.gpg && `+
			`printf 'deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_%s.x nodistro main\n' | %stee /etc/apt/sources.list.d/nodesource.list > /dev/null && `+
			`%s`,
		aptInstall(sudo, "ca-certificates curl gnupg"),
		sudo, sudo, ver, sudo,
		aptInstall(sudo, "nodejs"))
	if err := run.Exec(cmd); err != nil {
		return fmt.Errorf("installing Node.js: %w", err)
	}
	run.Exec("node --version")
	return nil
}

// provisionSetup runs setup steps with special install handling
func provisionSetup(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	for _, step := range mf.Setup {
		if step.Install != "" {
			pkg := strings.TrimSpace(step.Install)
			switch {
			case pkg == "docker":
				if err := installDocker(mf, run, sudo); err != nil {
					return err
				}
			case pkg == "postgres" || pkg == "postgresql":
				if err := installPostgres(mf, run, sudo); err != nil {
					return err
				}
			case pkg == "nodejs" || strings.HasPrefix(pkg, "nodejs-"):
				if err := installNodeJS(pkg, run, sudo); err != nil {
					return err
				}
			case pkg == "conduitd" || pkg == "conduit":
				// Skip — handled by provisionConduit via the conduit: block
				fmt.Printf("   🔌 conduitd: use the 'conduit:' block in Machinefile instead\n")
			default:
				if !validAptPackages(pkg) {
					return fmt.Errorf("invalid package specification: %q", pkg)
				}
				fmt.Printf("   📦 Installing %s...\n", pkg)
				if err := run.Exec(aptInstall(sudo, pkg)); err != nil {
					return fmt.Errorf("installing %s: %w", pkg, err)
				}
			}
		}
		if step.Clone != nil {
			if err := cloneRepo(step.Clone, mf, run); err != nil {
				return err
			}
		}
		if step.Cmd != "" {
			fmt.Printf("   ▶️  Running: %s\n", step.Cmd)
			if err := run.Exec(step.Cmd); err != nil {
				return fmt.Errorf("running cmd: %w", err)
			}
		}
		if step.Script != "" {
			fmt.Printf("   📜 Running script: %s\n", step.Script)
			if _, err := os.Stat(step.Script); os.IsNotExist(err) {
				return fmt.Errorf("script file not found: %s", step.Script)
			}
			randSuffix, err := generateRandomSecret(8)
			if err != nil {
				return err
			}
			remotePath := fmt.Sprintf("/tmp/mach-script-%s.sh", randSuffix)
			if err := run.CopyFile(step.Script, remotePath); err != nil {
				return fmt.Errorf("copying script %s: %w", step.Script, err)
			}
			qRemote := shellQuote(remotePath)
			runCmd := fmt.Sprintf("chmod 700 %s && %s%s; rc=$?; rm -f %s; exit $rc", qRemote, sudo, qRemote, qRemote)
			if err := run.Exec(runCmd); err != nil {
				return fmt.Errorf("running script %s: %w", step.Script, err)
			}
		}
	}
	return nil
}

// cloneRepo handles git clone with branch and PAT support via GIT_ASKPASS (never embedding PATs in CLI args).
func cloneRepo(c *machinefile.CloneSpec, mf *machinefile.Machinefile, run CommandRunner) error {
	if hasControlOrNewline(c.Repo) || hasControlOrNewline(c.Dest) || hasControlOrNewline(c.Branch) {
		return fmt.Errorf("clone spec contains invalid control/newline characters")
	}
	if strings.HasPrefix(c.Branch, "-") {
		return fmt.Errorf("invalid git branch: %q", c.Branch)
	}
	fmt.Printf("   📥 Cloning %s...\n", c.Repo)

	pat := ""
	if c.PATEnv != "" {
		pat = mf.Env[c.PATEnv]
		if pat == "" {
			pat = os.Getenv(c.PATEnv)
		}
		if hasControlOrNewline(pat) {
			return fmt.Errorf("PAT from %q contains invalid control/newline characters", c.PATEnv)
		}
	}

	branchFlag := ""
	if c.Branch != "" {
		branchFlag = fmt.Sprintf(" -b %s", shellQuote(c.Branch))
	}
	cloneArgs := fmt.Sprintf("%s -- %s %s", branchFlag, shellQuote(c.Repo), shellQuote(c.Dest))

	if pat != "" {
		// Pass PAT over stdin to a 0600 temp file and authenticate via a 0700 GIT_ASKPASS script
		// cleaned up on exit so the PAT never appears in git argv, ps output, or .git/config.
		cmd := fmt.Sprintf(
			"umask 077 && PATFILE=$(mktemp) && ASKPASS=$(mktemp) && "+
				"trap 'rm -f \"$PATFILE\" \"$ASKPASS\"' EXIT && "+
				"cat > \"$PATFILE\" && "+
				"printf '#!/bin/sh\\ncase \"$1\" in\\n  *Username*|*username*) printf \"%%s\\\\n\" \"x-access-token\" ;;\\n  *) cat \"$MACH_GIT_PAT_FILE\" ;;\\nesac\\n' > \"$ASKPASS\" && "+
				"chmod 700 \"$ASKPASS\" && "+
				"GIT_TERMINAL_PROMPT=0 MACH_GIT_PAT_FILE=\"$PATFILE\" GIT_ASKPASS=\"$ASKPASS\" git clone%s",
			cloneArgs)
		if err := run.ExecWithStdin(cmd, pat+"\n"); err != nil {
			return fmt.Errorf("cloning %s: %w", c.Repo, err)
		}
		return nil
	}

	cmd := "git clone" + cloneArgs
	if err := run.Exec(cmd); err != nil {
		return fmt.Errorf("cloning %s: %w", c.Repo, err)
	}
	return nil
}

// provisionServices creates systemd units for declared services
func provisionServices(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if len(mf.Services) == 0 {
		return nil
	}
	for _, svc := range mf.Services {
		if !validServiceName(svc.Name) {
			return fmt.Errorf("invalid service name: %q", svc.Name)
		}
		fmt.Printf("   ⚙️  Setting up service: %s\n", svc.Name)

		if svc.Install != "" {
			if !strings.HasPrefix(svc.Install, "https://") || hasControlOrNewline(svc.Install) {
				return fmt.Errorf("service %q install URL must be a single-line https:// URL", svc.Name)
			}
			if svc.SHA256 != "" && !validSHA256(svc.SHA256) {
				return fmt.Errorf("service %q has invalid sha256 digest", svc.Name)
			}
			fmt.Printf("   📥 Downloading %s...\n", svc.Install)
			binPath := shellQuote("/usr/local/bin/" + svc.Name)
			verifyStep := ""
			if svc.SHA256 != "" {
				verifyStep = fmt.Sprintf(`printf '%%s  %%s\n' %s "$TMPBIN" | sha256sum -c - && `,
					shellQuote(strings.ToLower(svc.SHA256)))
			}
			dlCmd := fmt.Sprintf(
				`TMPBIN=$(mktemp) && trap 'rm -f "$TMPBIN"' EXIT && `+
					`curl -fsSL --proto '=https' --tlsv1.2 -o "$TMPBIN" %s && %s%sinstall -m 0755 "$TMPBIN" %s`,
				shellQuote(svc.Install), verifyStep, sudo, binPath)
			if err := run.Exec(dlCmd); err != nil {
				return fmt.Errorf("downloading %s: %w", svc.Name, err)
			}
		}

		workdir := svc.Workdir
		if workdir == "" {
			workdir = "/opt/project"
		}
		svcUser := svc.User
		if svcUser == "" {
			svcUser = "root"
		}
		restart := svc.Restart
		if restart == "" {
			restart = "always"
		}
		if hasControlOrNewline(workdir) || hasControlOrNewline(svcUser) || hasControlOrNewline(svc.Cmd) || hasControlOrNewline(restart) {
			return fmt.Errorf("service %q contains invalid control/newline characters", svc.Name)
		}

		envKeys := make([]string, 0, len(svc.Env))
		for k := range svc.Env {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)

		var envLines string
		for _, k := range envKeys {
			v := svc.Env[k]
			if !validEnvKey(k) || hasControlOrNewline(v) {
				return fmt.Errorf("service %q has invalid environment variable %q", svc.Name, k)
			}
			envLines += fmt.Sprintf("Environment=%s=%s\n", k, v)
		}

		unit := fmt.Sprintf(`[Unit]
Description=%s
After=network.target

[Service]
Type=simple
User=%s
WorkingDirectory=%s
ExecStart=%s
Restart=%s
RestartSec=5
%s
[Install]
WantedBy=multi-user.target`, svc.Name, svcUser, workdir, svc.Cmd, restart, envLines)

		qUnitPath := shellQuote("/etc/systemd/system/" + svc.Name + ".service")
		writeCmd := fmt.Sprintf("printf '%%s\\n' %s | %stee %s > /dev/null",
			shellQuote(unit), sudo, qUnitPath)
		if err := run.Exec(writeCmd); err != nil {
			return fmt.Errorf("writing systemd unit for %s: %w", svc.Name, err)
		}

		qSvc := shellQuote(svc.Name)
		startCmd := fmt.Sprintf("%ssystemctl daemon-reload && %ssystemctl enable %s && %ssystemctl start %s",
			sudo, sudo, qSvc, sudo, qSvc)
		if err := run.Exec(startCmd); err != nil {
			return fmt.Errorf("starting service %s: %w", svc.Name, err)
		}
		fmt.Printf("   ✅ Service '%s' running\n", svc.Name)
	}
	return nil
}

const defaultConduitdURLBase = "https://downloads.myconduit.io/agent/latest/conduitd-linux-"

// provisionConduit downloads and installs the conduitd agent as a systemd service.
// Supply conduit.sha256 in the Machinefile to pin and strictly verify the binary digest;
// otherwise, a sidecar <download_url>.sha256 checksum file is verified if published.
func provisionConduit(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if mf.Conduit == nil {
		return nil
	}
	c := mf.Conduit
	if hasControlOrNewline(c.DeviceID) || hasControlOrNewline(c.GatewayURL) || hasControlOrNewline(c.DownloadURL) {
		return fmt.Errorf("conduit config contains invalid control/newline characters")
	}
	if c.SHA256 != "" && !validSHA256(c.SHA256) {
		return fmt.Errorf("conduit config has invalid sha256 digest")
	}
	fmt.Printf("   🔌 Installing conduitd agent...\n")

	dlURL := c.DownloadURL
	if dlURL == "" {
		// Auto-detect target arch by querying the remote host
		dlURL = defaultConduitdURLBase + "amd64" // default
	}
	if !strings.HasPrefix(dlURL, "https://") {
		return fmt.Errorf("conduit download_url must use https://")
	}

	// Stop existing conduitd if running (can't overwrite a running binary — ETXTBSY)
	run.Exec(fmt.Sprintf("%ssystemctl stop conduitd 2>/dev/null || true; %srm -f /usr/local/bin/conduitd", sudo, sudo))

	// Download to a temporary file over TLS >= 1.2, verify SHA-256 when pinned (or via sidecar if published),
	// and atomically install to /usr/local/bin/conduitd.
	verifyBlock := `if curl -fsSL --proto '=https' --tlsv1.2 -o "$TMPBIN.sha256" "${DL_URL}.sha256" 2>/dev/null; then EXPECTED=$(awk '{print $1; exit}' "$TMPBIN.sha256"); printf '%s  %s\n' "$EXPECTED" "$TMPBIN" | sha256sum -c -; fi`
	if c.SHA256 != "" {
		verifyBlock = fmt.Sprintf(`printf '%%s  %%s\n' %s "$TMPBIN" | sha256sum -c -`, shellQuote(strings.ToLower(c.SHA256)))
	}
	dlCmd := fmt.Sprintf(
		`ARCH=$(uname -m); `+
			`case "$ARCH" in aarch64|arm64) DL_ARCH=arm64;; *) DL_ARCH=amd64;; esac; `+
			`DL_URL=%s; `+
			`if printf '%%s' "$DL_URL" | grep -q 'amd64'; then DL_URL=$(printf '%%s' "$DL_URL" | sed "s/amd64/$DL_ARCH/"); fi; `+
			`TMPBIN=$(mktemp) && trap 'rm -f "$TMPBIN" "$TMPBIN.sha256"' EXIT && `+
			`echo "   Downloading conduitd ($DL_ARCH)..." && `+
			`curl -fsSL --proto '=https' --tlsv1.2 -o "$TMPBIN" "$DL_URL" && `+
			`%s && `+
			`%sinstall -m 0755 "$TMPBIN" /usr/local/bin/conduitd`,
		shellQuote(dlURL), verifyBlock, sudo)
	if err := run.Exec(dlCmd); err != nil {
		return fmt.Errorf("downloading conduitd: %w", err)
	}

	gwURL := c.GatewayURL
	if gwURL == "" {
		gwURL = "wss://gateway.myconduit.io"
	}

	// Create systemd service
	unit := fmt.Sprintf(`[Unit]
Description=Conduit Agent
After=network.target

[Service]
Type=simple
ExecStart=/usr/local/bin/conduitd run
Restart=always
RestartSec=5
Environment=CONDUIT_DEVICE_ID=%s
Environment=CONDUIT_GATEWAY_URL=%s

[Install]
WantedBy=multi-user.target`, c.DeviceID, gwURL)

	writeCmd := fmt.Sprintf("printf '%%s\\n' %s | %stee /etc/systemd/system/conduitd.service > /dev/null",
		shellQuote(unit), sudo)
	if err := run.Exec(writeCmd); err != nil {
		return fmt.Errorf("writing conduitd unit: %w", err)
	}

	startCmd := fmt.Sprintf("%ssystemctl daemon-reload && %ssystemctl enable conduitd && %ssystemctl start conduitd",
		sudo, sudo, sudo)
	if err := run.Exec(startCmd); err != nil {
		return fmt.Errorf("starting conduitd: %w", err)
	}

	fmt.Printf("   ✅ conduitd agent running (device: %s)\n", c.DeviceID)
	return nil
}

// provisionReverseProxy installs Caddy and configures routes
func provisionReverseProxy(mf *machinefile.Machinefile, run CommandRunner, sudo string) error {
	if mf.ReverseProxy == nil || len(mf.ReverseProxy.Routes) == 0 {
		return nil
	}
	if hasControlOrNewline(mf.ReverseProxy.Domain) || strings.ContainsAny(mf.ReverseProxy.Domain, "{}") {
		return fmt.Errorf("invalid reverse_proxy domain: %q", mf.ReverseProxy.Domain)
	}
	for _, route := range mf.ReverseProxy.Routes {
		if hasControlOrNewline(route.Path) || strings.ContainsAny(route.Path, "{}") ||
			hasControlOrNewline(route.Target) || strings.ContainsAny(route.Target, "{}") {
			return fmt.Errorf("invalid reverse_proxy route: path=%q target=%q", route.Path, route.Target)
		}
	}
	fmt.Printf("   🌐 Setting up reverse proxy (Caddy)...\n")

	installCmd := fmt.Sprintf(`%s && curl -1sLf --proto '=https' --tlsv1.2 'https://dl.cloudsmith.io/public/caddy/stable/gpg.key' | %sgpg --dearmor --yes -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg 2>/dev/null && curl -1sLf --proto '=https' --tlsv1.2 'https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt' | %stee /etc/apt/sources.list.d/caddy-stable.list > /dev/null && %s`,
		aptInstall(sudo, "debian-keyring debian-archive-keyring apt-transport-https curl gnupg"), sudo, sudo, aptInstall(sudo, "caddy"))
	if err := run.Exec(installCmd); err != nil {
		return fmt.Errorf("installing Caddy: %w", err)
	}

	host := ":443"
	tlsLine := "	tls internal"
	if mf.ReverseProxy.Domain != "" {
		host = mf.ReverseProxy.Domain
		tlsLine = ""
	}

	var caddyfile strings.Builder
	caddyfile.WriteString(host + " {\n")
	if tlsLine != "" {
		caddyfile.WriteString(tlsLine + "\n")
	}
	for _, route := range mf.ReverseProxy.Routes {
		if route.Path == "/" {
			caddyfile.WriteString(fmt.Sprintf("	reverse_proxy %s\n", route.Target))
		} else {
			caddyfile.WriteString(fmt.Sprintf("	handle_path %s {\n		reverse_proxy %s\n	}\n", route.Path, route.Target))
		}
	}
	caddyfile.WriteString("}\n")

	writeCmd := fmt.Sprintf("printf '%%s\\n' %s | %stee /etc/caddy/Caddyfile > /dev/null",
		shellQuote(caddyfile.String()), sudo)
	if err := run.Exec(writeCmd); err != nil {
		return fmt.Errorf("writing Caddyfile: %w", err)
	}

	startCmd := fmt.Sprintf("%ssystemctl enable caddy && %ssystemctl restart caddy", sudo, sudo)
	if err := run.Exec(startCmd); err != nil {
		return fmt.Errorf("starting Caddy: %w", err)
	}
	fmt.Printf("   ✅ Reverse proxy configured\n")
	return nil
}

// provisionMOTD sets the message of the day
func provisionMOTD(mf *machinefile.Machinefile, run CommandRunner, ip, sudo string) error {
	if mf.MOTD == "" {
		return nil
	}
	fmt.Printf("   📝 Setting MOTD...\n")

	motd := mf.MOTD
	motd = strings.ReplaceAll(motd, "{{ .Name }}", mf.Name)
	motd = strings.ReplaceAll(motd, "{{.Name}}", mf.Name)
	motd = strings.ReplaceAll(motd, "{{ .Provider }}", mf.Provider)
	motd = strings.ReplaceAll(motd, "{{.Provider}}", mf.Provider)
	motd = strings.ReplaceAll(motd, "{{ .IP }}", ip)
	motd = strings.ReplaceAll(motd, "{{.IP}}", ip)

	cmd := fmt.Sprintf("printf '%%s\\n' %s | %stee /etc/motd > /dev/null && %schmod -x /etc/update-motd.d/* 2>/dev/null; true",
		shellQuote(motd), sudo, sudo)
	return run.Exec(cmd)
}
