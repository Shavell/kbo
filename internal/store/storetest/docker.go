package storetest

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Images of the emulators the integration tests of the stores run
// against, pinned by digest.
const (
	AzuriteImage = "mcr.microsoft.com/azure-storage/azurite:3.38.0@sha256:c26024d62bf4a5b88a40968afd217234c00e1fc9a4790dc6105d1ca7979f6eec"
	FakeGCSImage = "fsouza/fake-gcs-server:1.56.1@sha256:797ce226d62f947c009dc40246b30cfb456b8473d8241407f9d6f2c04e4d69ef"
	SFTPImage    = "atmoz/sftp:alpine@sha256:20b882ac9063f3e27f7598cabb5e06d1451ca6b9ca89de0a33e845d4686c2023"
)

// SFTPStart starts the SFTP server image after giving /home back to root
// with mode 0755. Copying files below /home/<user> into the container
// keeps their owner on /home (docker cp keeps the source's owner, not
// root when the tests run unprivileged), and the server refuses to
// chroot below a directory that is not root's alone. Run it with sh -c,
// the image's arguments following "sh".
const SFTPStart = `chown root:root /home && chmod 755 /home && exec /entrypoint "$@"`

// Container describes a container a test started.
type Container struct {
	// Name of the container.
	Name string
	// Port is the host port, on 127.0.0.1, of the container's port.
	Port int
}

// Address returns "127.0.0.1:<port>".
func (c *Container) Address() string { return fmt.Sprintf("127.0.0.1:%d", c.Port) }

// ContainerSpec describes a container to start.
type ContainerSpec struct {
	// Name is part of the container's name.
	Name string
	// Image to run.
	Image string
	// Port of the container to publish on 127.0.0.1.
	Port int
	// Entrypoint, when set, replaces the image's entrypoint.
	Entrypoint string
	// Args follow the image on the command line; "{port}" in them is
	// replaced with the host port.
	Args []string
	// Files are copied into the container before it starts: the path in
	// the container and the content. Files get the mode 0600, directories
	// that do not exist yet 0755.
	Files map[string][]byte
}

var dockerCheck struct {
	once   sync.Once
	reason string
}

// dockerUnavailable returns why Docker cannot be used, or "".
func dockerUnavailable() string {
	dockerCheck.once.Do(func() {
		switch v := strings.ToLower(os.Getenv("KBO_TEST_DOCKER")); v {
		case "0", "false", "no", "off":
			dockerCheck.reason = "KBO_TEST_DOCKER=" + v
			return
		}
		if _, err := exec.LookPath("docker"); err != nil {
			dockerCheck.reason = "no docker command"
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
			dockerCheck.reason = "the Docker daemon does not answer: " + strings.TrimSpace(string(out))
		}
	})
	return dockerCheck.reason
}

// StartContainer starts a container for the test and removes it when the
// test ends. It skips the test when Docker cannot be used (no docker
// command, no daemon, or KBO_TEST_DOCKER=0) or the image cannot be
// pulled. Container names start with KBO_TEST_CONTAINER_PREFIX, by
// default "kbo-test". The container's port is published on a free port
// of 127.0.0.1, within KBO_TEST_PORTS ("<first>-<last>") when it is set,
// so that tests on a host shared with others keep to the ports they were
// given.
func StartContainer(t testing.TB, spec ContainerSpec) *Container {
	t.Helper()
	if reason := dockerUnavailable(); reason != "" {
		t.Skipf("Docker is not available (%s): no %s container to test against", reason, spec.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "docker", "image", "inspect", spec.Image).Run(); err != nil { //nolint:gosec // a test runs docker with its own arguments
		if out, err := exec.CommandContext(ctx, "docker", "pull", "-q", spec.Image).CombinedOutput(); err != nil { //nolint:gosec // as above
			t.Skipf("cannot pull %s: %v: %s", spec.Image, err, strings.TrimSpace(string(out)))
		}
	}
	prefix := os.Getenv("KBO_TEST_CONTAINER_PREFIX")
	if prefix == "" {
		prefix = "kbo-test"
	}
	files := ""
	if len(spec.Files) > 0 {
		// One tree with every file, copied over the container's root:
		// missing directories are created on the way.
		files = t.TempDir()
		// The tree's root stands for the container's root directory.
		if err := os.Chmod(files, 0o755); err != nil { //nolint:gosec // as above
			t.Fatal(err)
		}
		for target, content := range spec.Files {
			local := filepath.Join(files, filepath.FromSlash(strings.TrimPrefix(target, "/")))
			if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil { //nolint:gosec // directories of a test container
				t.Fatal(err)
			}
			if err := os.WriteFile(local, content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Another test process may publish the port that was free a moment
	// ago: then the container does not start, and another port is tried.
	for attempt := 1; ; attempt++ {
		port := freePort(t)
		var nonce [4]byte
		_, _ = rand.Read(nonce[:])
		c := &Container{Name: prefix + "-" + spec.Name + "-" + hex.EncodeToString(nonce[:]), Port: port}
		args := []string{"create", "--name", c.Name, "--label", "kbo-test=true",
			"-p", fmt.Sprintf("127.0.0.1:%d:%d", port, spec.Port)}
		if spec.Entrypoint != "" {
			args = append(args, "--entrypoint", spec.Entrypoint)
		}
		args = append(args, spec.Image)
		for _, a := range spec.Args {
			args = append(args, strings.ReplaceAll(a, "{port}", fmt.Sprint(port)))
		}
		docker(ctx, t, args...)
		remove := func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_ = exec.CommandContext(ctx, "docker", "rm", "-f", "-v", c.Name).Run() //nolint:gosec // as above
		}
		if files != "" {
			if out, err := exec.CommandContext(ctx, "docker", "cp", files+"/.", c.Name+":/").CombinedOutput(); err != nil { //nolint:gosec // as above
				remove()
				t.Fatalf("docker cp: %v: %s", err, strings.TrimSpace(string(out)))
			}
		}
		out, err := exec.CommandContext(ctx, "docker", "start", c.Name).CombinedOutput() //nolint:gosec // as above
		if err != nil {
			remove()
			if attempt < 5 && portTaken(string(out)) {
				continue
			}
			t.Fatalf("docker start: %v: %s", err, strings.TrimSpace(string(out)))
		}
		t.Cleanup(func() {
			if t.Failed() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				out, _ := exec.CommandContext(ctx, "docker", "logs", "--tail", "40", c.Name).CombinedOutput() //nolint:gosec // as above
				t.Logf("logs of %s:\n%s", c.Name, out)
			}
			remove()
		})
		return c
	}
}

// portTaken reports whether Docker could not publish a port because
// something else holds it.
func portTaken(out string) bool {
	return strings.Contains(out, "port is already allocated") || strings.Contains(out, "address already in use")
}

func docker(ctx context.Context, t testing.TB, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
}

// ports are the ports of KBO_TEST_PORTS this process handed out.
var ports struct {
	sync.Mutex
	given map[int]bool
}

// freePort returns a TCP port of 127.0.0.1 that nothing listens on: any
// such port, or one of KBO_TEST_PORTS ("23820-23829") that this process
// did not hand out yet.
func freePort(t testing.TB) int {
	t.Helper()
	first, last, ok := portRange(t)
	if !ok {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	ports.Lock()
	defer ports.Unlock()
	if ports.given == nil {
		ports.given = map[int]bool{}
	}
	n := last - first + 1
	// A random start: other test processes most likely start elsewhere.
	var r [2]byte
	_, _ = rand.Read(r[:])
	start := int(binary.BigEndian.Uint16(r[:])) % n
	for i := range n {
		port := first + (start+i)%n
		if ports.given[port] {
			continue
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = l.Close()
		ports.given[port] = true
		return port
	}
	t.Fatalf("no free port in KBO_TEST_PORTS=%d-%d", first, last)
	return 0
}

// portRange returns the range of KBO_TEST_PORTS, if it is set.
func portRange(t testing.TB) (first, last int, ok bool) {
	t.Helper()
	raw := os.Getenv("KBO_TEST_PORTS")
	if raw == "" {
		return 0, 0, false
	}
	a, b, found := strings.Cut(raw, "-")
	first, err1 := strconv.Atoi(a)
	last, err2 := strconv.Atoi(b)
	if !found || err1 != nil || err2 != nil || first < 1 || last > 65535 || first > last {
		t.Fatalf("KBO_TEST_PORTS=%q: want <first>-<last>, such as 23820-23829", raw)
	}
	return first, last, true
}

// WaitFor calls ready until it succeeds or the timeout passes, and then
// fails the test with its last error.
func WaitFor(t testing.TB, timeout time.Duration, ready func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := ready()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not ready after %v: %v", timeout, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// RandomPrefix returns a fresh prefix for one test's objects.
func RandomPrefix() string {
	var nonce [6]byte
	_, _ = rand.Read(nonce[:])
	return "test-" + hex.EncodeToString(nonce[:])
}
