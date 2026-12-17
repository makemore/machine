package adapter

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// CommandRunner abstracts how commands are executed on a target machine.
// SSH-based runners use ssh/scp, Lima uses limactl shell.
type CommandRunner interface {
	// Exec runs a command on the target machine
	Exec(command string) error
	// ExecWithStdin runs a command on the target machine with data piped to stdin
	ExecWithStdin(command, stdin string) error
	// CopyFile copies a local file to the target machine
	CopyFile(localPath, remotePath string) error
}

// SSHRunner executes commands via SSH
type SSHRunner struct {
	User           string
	IP             string
	KeyPath        string // optional: explicit path to private key
	KnownHostsFile string // optional: explicit known_hosts file (defaults to OpenSSH default or MACH_KNOWN_HOSTS)
}

// sshKeyArgs returns -i flags if a key path is set
func (r *SSHRunner) sshKeyArgs() []string {
	if r.KeyPath != "" {
		return []string{"-i", r.KeyPath}
	}
	return nil
}

// sshBaseArgs returns hardened SSH options (TOFU on first connect, never /dev/null).
func (r *SSHRunner) sshBaseArgs() []string {
	args := []string{
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=10",
	}
	knownHosts := r.KnownHostsFile
	if knownHosts == "" {
		knownHosts = os.Getenv("MACH_KNOWN_HOSTS")
	}
	if knownHosts != "" {
		args = append(args, "-o", "UserKnownHostsFile="+knownHosts)
	}
	args = append(args, r.sshKeyArgs()...)
	return args
}

func (r *SSHRunner) sshArgs(command string) []string {
	args := r.sshBaseArgs()
	args = append(args, fmt.Sprintf("%s@%s", r.User, r.IP), command)
	return args
}

func (r *SSHRunner) scpArgs(localPath, remotePath string) []string {
	args := r.sshBaseArgs()
	args = append(args, localPath, fmt.Sprintf("%s@%s:%s", r.User, r.IP, remotePath))
	return args
}

func (r *SSHRunner) Exec(command string) error {
	cmd := exec.Command("ssh", r.sshArgs(command)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (r *SSHRunner) ExecWithStdin(command, stdin string) error {
	cmd := exec.Command("ssh", r.sshArgs(command)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (r *SSHRunner) CopyFile(localPath, remotePath string) error {
	cmd := exec.Command("scp", r.scpArgs(localPath, remotePath)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// LimaRunner executes commands via limactl shell
type LimaRunner struct {
	Name string
}

func (r *LimaRunner) Exec(command string) error {
	// Run as root, clearing SUDO_* vars so npm doesn't drop privileges
	wrapped := "unset SUDO_UID SUDO_GID SUDO_USER SUDO_COMMAND; export HOME=/root DEBIAN_FRONTEND=noninteractive; " + command
	cmd := exec.Command("limactl", "shell", "--workdir=/", r.Name, "sudo", "bash", "-c", wrapped)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (r *LimaRunner) ExecWithStdin(command, stdin string) error {
	wrapped := "unset SUDO_UID SUDO_GID SUDO_USER SUDO_COMMAND; export HOME=/root DEBIAN_FRONTEND=noninteractive; " + command
	cmd := exec.Command("limactl", "shell", "--workdir=/", r.Name, "sudo", "bash", "-c", wrapped)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (r *LimaRunner) CopyFile(localPath, remotePath string) error {
	cmd := exec.Command("limactl", "copy", localPath, fmt.Sprintf("%s:%s", r.Name, remotePath))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
