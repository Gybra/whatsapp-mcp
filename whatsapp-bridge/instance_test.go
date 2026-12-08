package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseInstance(t *testing.T) {
	for _, name := range []string{"work", "a", "acme-2", "a-b-c", strings.Repeat("x", 32)} {
		if i, err := ParseInstance(name); err != nil || i.Name != name {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "default", "Work", "-a", "a-", "a_b", "a.b", "a--b", "../x", "a/b", strings.Repeat("x", 33), "работа"} {
		if _, err := ParseInstance(name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestInstanceNamesAndArgs(t *testing.T) {
	base := filepath.Join("data", appName)
	if (Instance{}).DataDir(base) != base || strings.Join((Instance{}).Args("bridge"), " ") != "bridge" {
		t.Fatal("the default instance must keep today's directory and arguments")
	}
	work := Instance{Name: "work"}
	if work.DataDir(base) != base+"-work" {
		t.Fatalf("data dir: %s", work.DataDir(base))
	}
	if got := strings.Join(work.Args("bridge"), " "); got != "--instance work bridge" {
		t.Fatalf("args: %s", got)
	}
	if got := work.Command("stop"); got != "whatsapp-mcp --instance work stop" {
		t.Fatalf("command: %s", got)
	}
}

func recordPort(t *testing.T, dir string, port int) {
	t.Helper()
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(filepath.Join(dir, portFile), []byte(strconv.Itoa(port)+"\n"), false); err != nil {
		t.Fatal(err)
	}
}

func portOf(t *testing.T, address string) int {
	t.Helper()
	_, p, err := net.SplitHostPort(address)
	port, _ := strconv.Atoi(p)
	if err != nil || port < firstInstPort || port > lastInstPort {
		t.Fatalf("address %q outside the instance range", address)
	}
	return port
}

func TestInstanceAddress(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, appName)
	if a, err := (Instance{}).Address(base, true); err != nil || a != apiAddress {
		t.Fatalf("default address: %q %v", a, err)
	}
	if _, err := os.Stat(base); err == nil {
		t.Fatal("the default instance must not write a port file")
	}

	// Another instance already owns the first port of the range.
	recordPort(t, filepath.Join(root, appName+"-other"), firstInstPort)
	work := Instance{Name: "work"}
	dir := work.DataDir(base)
	if a, err := work.Address(dir, false); err != nil || a != "" {
		t.Fatalf("a named instance that never ran has no address: %q %v", a, err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("looking up an address must not create the instance")
	}
	first, err := work.Address(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	port := portOf(t, first)
	if port == firstInstPort {
		t.Fatal("allocated the port of another instance")
	}
	if again, _ := work.Address(dir, true); again != first {
		t.Fatalf("the port changed: %s then %s", first, again)
	}
	if again, _ := work.Address(dir, false); again != first {
		t.Fatalf("the recorded port is not read back: %s", again)
	}
	if err := checkPrivateFile(filepath.Join(dir, portFile)); err != nil {
		t.Fatalf("the port file is not private: %v", err)
	}

	// A port something else listens on is skipped.
	busy := port + 1
	l, err := net.Listen("tcp4", portAddress(busy))
	for err != nil {
		busy++
		l, err = net.Listen("tcp4", portAddress(busy))
	}
	defer l.Close()
	third := Instance{Name: "third"}
	got, err := third.Address(third.DataDir(base), true)
	if err != nil {
		t.Fatal(err)
	}
	if p := portOf(t, got); p == busy || p == port || p == firstInstPort {
		t.Fatalf("allocated a taken port %d", p)
	}

	// A damaged port file is reported, not replaced.
	bad := Instance{Name: "bad"}
	recordPortText(t, bad.DataDir(base), "80\n")
	if _, err := bad.Address(bad.DataDir(base), true); err == nil {
		t.Fatal("a port outside the range was accepted")
	}
}

func recordPortText(t *testing.T, dir, text string) {
	t.Helper()
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(filepath.Join(dir, portFile), []byte(text), false); err != nil {
		t.Fatal(err)
	}
}

func TestInstanceServices(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		cfg := serviceConfig(t, platform)
		if platform == "windows" {
			cfg.BinaryPath = `C:\Tools\whatsapp-mcp.exe`
		}
		cfg.Instance = Instance{Name: "work"}
		definition, err := GenerateService(cfg)
		if err != nil {
			t.Fatal(err)
		}
		text := string(definition)
		var want []string
		switch platform {
		case "darwin":
			want = []string{"<string>io.github.gybra.whatsapp-mcp.work</string>", "<string>--instance</string>\n\t\t<string>work</string>\n\t\t<string>bridge</string>\n\t</array>"}
			if err := xml.Unmarshal(definition, new(struct{})); err != nil {
				t.Fatalf("plist is not valid XML: %v", err)
			}
		case "linux":
			want = []string{` --instance work bridge` + "\n"}
		case "windows":
			want = []string{"<Arguments>--instance work bridge</Arguments>"}
		}
		if platform == "darwin" {
			want = append(want, `Remove with: whatsapp-mcp autostart disable, for instance "work"`)
		} else {
			want = append(want, "Remove with: whatsapp-mcp --instance work autostart disable")
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s definition lacks %q:\n%s", platform, w, text)
			}
		}
		runner := &commandLog{}
		if err := EnableAutostart(context.Background(), cfg, runner.run); err != nil {
			t.Fatal(err)
		}
		if err := StartService(context.Background(), cfg, runner.run); err != nil {
			t.Fatal(err)
		}
		calls := ""
		for _, c := range runner.calls {
			calls += strings.Join(c, " ") + "\n"
		}
		names := map[string]string{"darwin": "gui/501/io.github.gybra.whatsapp-mcp.work", "linux": "whatsapp-mcp-work.service", "windows": "/TN whatsapp-mcp-work "}
		if !strings.Contains(calls, names[platform]) || strings.Contains(calls, "whatsapp-mcp.service") || strings.Contains(calls, "/TN whatsapp-mcp ") {
			t.Errorf("%s service commands do not name the instance:\n%s", platform, calls)
		}
		if platform == "darwin" {
			path := filepath.Join(cfg.Home, "Library", "LaunchAgents", "io.github.gybra.whatsapp-mcp.work.plist")
			if !AutostartEnabled(context.Background(), cfg, runner.run) {
				t.Fatalf("%s not reported as enabled", path)
			}
			if lint, err := exec.LookPath("plutil"); err == nil {
				if out, err := exec.Command(lint, "-lint", path).CombinedOutput(); err != nil {
					t.Fatalf("plutil rejects the LaunchAgent: %s", out)
				}
			}
			defaultCfg := cfg
			defaultCfg.Instance = Instance{}
			if AutostartEnabled(context.Background(), defaultCfg, runner.run) {
				t.Fatal("the instance's service was taken for the default one")
			}
		}
	}
}

func TestCLIInstance(t *testing.T) {
	h := newCLIHarness(t)
	if code := h.run("--instance"); code != 2 {
		t.Fatalf("--instance without a name: %d", code)
	}
	if code := h.run("--instance", "Bad Name", "status"); code != 1 || !strings.Contains(h.errOut.String(), "instance name") {
		t.Fatalf("invalid name: %d %q", code, h.errOut.String())
	}
	if code := h.run("--instance", "work", "start"); code != 0 {
		t.Fatalf("start: %d %q", code, h.errOut.String())
	}
	if got := strings.Join(h.spawned[0][1:], " "); got != "--instance work bridge" {
		t.Fatalf("spawned %q", got)
	}
	h.running = false
	if code := h.run("start"); code != 0 || strings.Join(h.spawned[1][1:], " ") != "bridge" {
		t.Fatalf("--instance leaked into the next run: %v", h.spawned)
	}
}

func TestCLIInstanceStatusReportsPort(t *testing.T) {
	h := newCLIHarness(t)
	h.cli.Link = func(_ context.Context, dataDir, address string, _ func(LinkEvent), _ func(string) (bool, error)) error {
		if !strings.HasSuffix(dataDir, "data-work") || address == "" || address == apiAddress {
			t.Errorf("link got %s %s", dataDir, address)
		}
		return nil
	}
	status := func(args ...string) CLIStatus {
		t.Helper()
		var s CLIStatus
		if code := h.run(append(args, "status", "--json")...); code != 0 || json.Unmarshal(h.out.Bytes(), &s) != nil {
			t.Fatalf("status: %d %q", code, h.out.String())
		}
		return s
	}
	if s := status("--instance", "work"); s.APIPort != 0 || !strings.HasSuffix(s.DataDir, "data-work") {
		t.Fatalf("a named instance that never ran: %+v", s)
	}
	if code := h.run("--instance", "work", "link", "--json"); code != 0 {
		t.Fatalf("link: %d %q", code, h.errOut.String())
	}
	if s := status("--instance", "work"); s.APIPort < firstInstPort || s.APIPort > lastInstPort {
		t.Fatalf("port after link: %+v", s)
	}
	if s := status(); s.APIPort != 8080 || !strings.HasSuffix(s.DataDir, "data") {
		t.Fatalf("default status: %+v", s)
	}
}

// Two instances run side by side, and the CLI's own status and stop reach the selected one.
func TestInstanceBridgesRunSideBySide(t *testing.T) {
	base := filepath.Join(t.TempDir(), appName)
	type running struct {
		dir  string
		done chan error
	}
	var bridges []running
	for _, name := range []string{"one", "two"} {
		instance := Instance{Name: name}
		dir := instance.DataDir(base)
		address, err := instance.Address(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		ready, done := make(chan struct{}), make(chan error, 1)
		go func() { done <- runBridge(context.Background(), dir, address, io.Discard, func() { close(ready) }) }()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("%s exited: %v", name, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not start", name)
		}
		bridges = append(bridges, running{dir, done})
	}
	if c := newCLI(); c.Status != nil || c.Shutdown != nil {
		t.Fatal("newCLI's status and shutdown must follow --instance, not capture the default instance")
	}
	var out, errOut bytes.Buffer
	cli := &CLI{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut, DataDir: base, Command: (&commandLog{}).run,
		Service: ServiceConfig{Platform: "linux", Home: t.TempDir(), ConfigHome: t.TempDir()}, WaitStep: 10 * time.Millisecond}
	var s CLIStatus
	if code := cli.Run(context.Background(), []string{"--instance", "one", "status", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &s) != nil {
		t.Fatalf("status: %d %q %q", code, out.String(), errOut.String())
	}
	if !s.Running || s.State != "unpaired" || s.DataDir != bridges[0].dir {
		t.Fatalf("status of instance one: %+v", s)
	}
	if code := cli.Run(context.Background(), []string{"--instance", "one", "stop"}); code != 0 {
		t.Fatalf("stop: %q", errOut.String())
	}
	select {
	case err := <-bridges[0].done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("instance one did not stop")
	}
	out.Reset()
	if code := cli.Run(context.Background(), []string{"--instance", "two", "status", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &s) != nil || !s.Running {
		t.Fatalf("stopping one stopped two: %q", out.String())
	}
	cli.Run(context.Background(), []string{"--instance", "two", "stop"})
	<-bridges[1].done
}

func TestInstancesAllocatingTogetherGetDistinctPorts(t *testing.T) {
	base := filepath.Join(t.TempDir(), appName)
	const n = 8
	addresses := make(chan string, n)
	errs := make(chan error, n)
	for i := range n {
		go func() {
			instance := Instance{Name: "acct" + strconv.Itoa(i)}
			address, err := instance.Address(instance.DataDir(base), true)
			addresses <- address
			errs <- err
		}()
	}
	seen := map[string]bool{}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		address := <-addresses
		if seen[address] {
			t.Fatalf("two instances got %s", address)
		}
		seen[address] = true
	}
}

// The parent directory is listed literally: pattern characters in it must not hide other instances.
func TestInstancePortsUnderPatternCharacters(t *testing.T) {
	base := filepath.Join(t.TempDir(), "data[1]*?", appName)
	one, two := Instance{Name: "one"}, Instance{Name: "two"}
	first, err := one.Address(one.DataDir(base), true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := two.Address(two.DataDir(base), true)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("both instances got %s", first)
	}
}

func TestCLIHintsNameTheInstance(t *testing.T) {
	h := newCLIHarness(t)
	h.run("--instance", "work", "status")
	if out := h.out.String(); !strings.Contains(out, "whatsapp-mcp --instance work start") || !strings.Contains(out, "whatsapp-mcp --instance work setup") {
		t.Fatalf("status hints: %q", out)
	}
	if code := h.run("--instance", "work", "uninstall"); code != 0 || !strings.Contains(h.out.String(), "whatsapp-mcp --instance work uninstall --purge") {
		t.Fatalf("uninstall must point to this instance's purge, not the default one's: %d %q", code, h.out.String())
	}
	h.run("uninstall")
	if !strings.Contains(h.out.String(), "(delete it with whatsapp-mcp uninstall --purge)") {
		t.Fatalf("default hint changed: %q", h.out.String())
	}
}
