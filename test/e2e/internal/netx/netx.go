package netx

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"time"
)

type Env struct {
	Stamp     string
	Network   string
	Volume    string
	SMSName   string
	SSHDName  string
	Client    string
	Image     string
	Keep      bool
	ResultDir string
}

func run(cmd string, args ...string) (string, error) {
	c := exec.Command(cmd, args...)
	var out, errb bytes.Buffer
	c.Stdout = &out
	c.Stderr = &errb
	if err := c.Run(); err != nil {
		return out.String() + errb.String(), fmt.Errorf("%s %s: %v: %s", cmd, strings.Join(args, " "), err, errb.String())
	}
	return out.String(), nil
}

func uniqueStamp() string {
	now := time.Now().Local().Format("01021504")
	return fmt.Sprintf("%s-%04x", now, rand.Intn(0xffff))
}

func Setup(image string) (*Env, error) {
	stamp := uniqueStamp()
	e := &Env{
		Stamp:    stamp,
		Network:  "sms-e2e-net-" + stamp,
		Volume:   "sms-e2e-data-" + stamp,
		SMSName:  "sms-e2e-" + stamp + "-sms",
		SSHDName: "sms-e2e-" + stamp + "-sshd",
		Client:   "sms-e2e-" + stamp + "-client",
		Image:    image,
		Keep:     os.Getenv("E2E_KEEP") == "1",
	}
	if _, err := run("docker", "network", "create", e.Network); err != nil {
		return nil, fmt.Errorf("create network: %w", err)
	}
	if _, err := run("docker", "volume", "create", e.Volume); err != nil {
		e.Teardown()
		return nil, fmt.Errorf("create volume: %w", err)
	}
	if _, err := run("docker", "run", "--rm", "-v", e.Volume+":/data", "alpine:3.20",
		"sh", "-c", "chown -R 1000:1000 /data 2>/dev/null || chown -R 100 /data; chmod 700 /data"); err != nil {
		e.Teardown()
		return nil, fmt.Errorf("chown volume: %w", err)
	}
	if _, err := run("docker", "run", "-d",
		"--name", e.SSHDName, "--network", e.Network, "--network-alias", "sshd",
		"sms-test-sshd:local"); err != nil {
		e.Teardown()
		return nil, fmt.Errorf("start sshd: %w", err)
	}
	if _, err := run("docker", "run", "-d",
		"--name", e.SMSName, "--network", e.Network, "--network-alias", "sms",
		"-e", "SMS_DATA=/data",
		"-e", "SMS_BASE_URL=http://sms:8080",
		"-e", "SMS_DEBUG=1",
		"-e", "SMS_LOG_LEVEL=debug",
		"-v", e.Volume+":/data",
		e.Image); err != nil {
		e.Teardown()
		return nil, fmt.Errorf("start sms: %w", err)
	}
	if _, err := run("docker", "run", "-d",
		"--name", e.Client, "--network", e.Network,
		"curlimages/curl:8.10.1", "sleep", "3600"); err != nil {
		e.Teardown()
		return nil, fmt.Errorf("start client: %w", err)
	}
	return e, nil
}

func (e *Env) Exec(container string, args ...string) (string, error) {
	full := append([]string{"exec", container}, args...)
	return run("docker", full...)
}

func (e *Env) Ready(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := e.Exec(e.SMSName, "wget", "-qO-", "http://localhost:8080/healthz")
		if err == nil && strings.Contains(out, "ok") {
			return nil
		}
		time.Sleep(time.Second)
	}
	logs, _ := run("docker", "logs", "--tail", "50", e.SMSName)
	return fmt.Errorf("sms not ready: %s", logs)
}

func (e *Env) DumpLogs(dir string) {
	for _, c := range []struct{ name, file string }{
		{e.SMSName, dir + "/sms.log"},
		{e.SSHDName, dir + "/sshd.log"},
	} {
		out, _ := run("docker", "logs", c.name)
		_ = os.WriteFile(c.file, []byte(out), 0o644)
	}
}

func (e *Env) Teardown() {
	if e.Keep {
		fmt.Printf("E2E_KEEP=1, keeping: net=%s vol=%s sms=%s sshd=%s client=%s\n", e.Network, e.Volume, e.SMSName, e.SSHDName, e.Client)
		return
	}
	_, _ = run("docker", "rm", "-f", e.SMSName, e.SSHDName, e.Client)
	_, _ = run("docker", "network", "rm", e.Network)
	_, _ = run("docker", "volume", "rm", e.Volume)
}
