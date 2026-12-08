package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// An instance is one WhatsApp account's bridge: its own data directory, loopback
// port and autostart service. The zero value is the default instance, with the
// directory, port and service names whatsapp-mcp has always used.
type Instance struct {
	Name string
}

const (
	portFile      = "api-port"
	firstInstPort = 8100 // named instances use 8100-8199: away from the default 8080, tg-mcp's ports and the ephemeral range
	lastInstPort  = 8199
)

// Single hyphens only: names appear in XML comments of the macOS service, which cannot contain "--".
var instanceName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// ParseInstance validates a name given with --instance.
func ParseInstance(name string) (Instance, error) {
	if name == "default" {
		return Instance{}, errors.New(`"default" is the instance used without --instance; leave the flag out`)
	}
	if len(name) > 32 || !instanceName.MatchString(name) {
		return Instance{}, errors.New("an instance name has 1-32 lowercase letters and digits, optionally separated by single hyphens")
	}
	return Instance{Name: name}, nil
}

// DataDir derives the instance's directory from the default one. Named instances are
// siblings, so deleting one account's data never touches another's.
func (i Instance) DataDir(defaultDir string) string {
	if i.Name == "" {
		return defaultDir
	}
	return defaultDir + "-" + i.Name
}

// Args prefixes a command with the flag that selects this instance.
func (i Instance) Args(command ...string) []string {
	if i.Name == "" {
		return command
	}
	return append([]string{"--instance", i.Name}, command...)
}

// Command is how the user runs a command for this instance, for messages.
func (i Instance) Command(command ...string) string {
	return strings.Join(append([]string{appName}, i.Args(command...)...), " ")
}

// Address returns the instance's loopback API address. A named instance records its
// port on first use; until then, without allocate, it returns "".
func (i Instance) Address(dataDir string, allocate bool) (string, error) {
	if i.Name == "" {
		return apiAddress, nil
	}
	port, err := readPort(filepath.Join(dataDir, portFile))
	switch {
	case err == nil:
		return portAddress(port), nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	case !allocate:
		return "", nil
	}
	if err := EnsurePrivateDir(dataDir); err != nil {
		return "", err
	}
	port, err = allocatePort(dataDir)
	if err != nil {
		return "", err
	}
	return portAddress(port), nil
}

func portAddress(port int) string {
	if port == 0 {
		return ""
	}
	return "127.0.0.1:" + strconv.Itoa(port)
}

func readPort(path string) (int, error) {
	data, err := readPrivateFile(path, 16)
	if err != nil {
		return 0, err
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || port < firstInstPort || port > lastInstPort {
		return 0, fmt.Errorf("%s does not hold a port between %d and %d", path, firstInstPort, lastInstPort)
	}
	return port, nil
}

// allocatePort records the first port of the range that nothing listens on and no other
// instance recorded. If another process recorded one for this instance first, that one wins.
func allocatePort(dataDir string) (int, error) {
	path := filepath.Join(dataDir, portFile)
	for port := firstInstPort; port <= lastInstPort; port++ {
		// Holding the port while checking and recording it keeps two instances that
		// allocate at the same time from taking the same one.
		listener, err := net.Listen("tcp4", portAddress(port))
		if err != nil {
			continue
		}
		if portRecorded(dataDir, port) {
			listener.Close()
			continue
		}
		err = writePrivateFile(path, []byte(strconv.Itoa(port)+"\n"), false)
		listener.Close()
		if errors.Is(err, fs.ErrExist) {
			return readPort(path)
		}
		return port, err
	}
	return 0, fmt.Errorf("no free port between %d and %d for this instance", firstInstPort, lastInstPort)
}

// portRecorded reports whether another instance next to dataDir recorded port. The
// directory is listed, not globbed, because its path may contain pattern characters.
func portRecorded(dataDir string, port int) bool {
	parent := filepath.Dir(dataDir)
	entries, _ := os.ReadDir(parent)
	for _, entry := range entries {
		dir := filepath.Join(parent, entry.Name())
		if !strings.HasPrefix(entry.Name(), appName+"-") || dir == dataDir {
			continue
		}
		if recorded, err := readPort(filepath.Join(dir, portFile)); err == nil && recorded == port {
			return true
		}
	}
	return false
}
