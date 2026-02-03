package main

import (
	"bufio"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	appName          = "clawpods"
	defaultImageTag  = "openclaw-managed:latest"
	dockerfilePath   = "Dockerfile.clawpods"
	containerPortUI  = 18789
	containerPortCvs = 18793
)

//go:embed Dockerfile.clawpods
var embeddedDockerfileFS embed.FS

type Instance struct {
	Name          string    `json:"name"`
	Container     string    `json:"container"`
	Image         string    `json:"image"`
	DashboardPort int       `json:"dashboardPort"`
	CanvasPort    int       `json:"canvasPort,omitempty"`
	Token         string    `json:"token"`
	CreatedAt     time.Time `json:"createdAt"`
}

type Store struct {
	Instances map[string]Instance `json:"instances"`
}

func main() {
	if len(os.Args) < 2 {
		printHelp(os.Stdout)
		os.Exit(2)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "help", "-h", "--help":
		printHelp(os.Stdout)
		return
	case "create":
		must(runCreate(args))
	case "list", "ls":
		must(runList(args))
	case "configure", "config":
		must(runConfigure(args))
	case "delete", "rm":
		must(runDelete(args))
	default:
		fmt.Fprintf(os.Stderr, "%s: unknown command: %s\n\n", appName, cmd)
		printHelp(os.Stderr)
		os.Exit(2)
	}
}

func printHelp(w io.Writer) {
	fmt.Fprintf(w, "%s manages multiple OpenClaw gateway instances via Docker.\n\n", appName)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintf(w, "  %s create       Create a new instance (interactive)\n", appName)
	fmt.Fprintf(w, "  %s list         List instances\n", appName)
	fmt.Fprintf(w, "  %s configure    Attach and run onboarding (or a shell)\n", appName)
	fmt.Fprintf(w, "  %s delete       Stop + remove an instance (with confirmation)\n", appName)
	fmt.Fprintln(w, "\nNotes:")
	fmt.Fprintf(w, "- Container UI port inside each container: %d (dashboard / gateway)\n", containerPortUI)
	fmt.Fprintf(w, "- Canvas host port inside each container: %d (optional, for some node webviews)\n", containerPortCvs)
	fmt.Fprintf(w, "- Image used: %s (built locally from %s if missing)\n", defaultImageTag, dockerfilePath)
	fmt.Fprintf(w, "- Metadata stored at: %s\n", mustStorePath())
	fmt.Fprintln(w, "\nExamples:")
	fmt.Fprintf(w, "  %s create\n", appName)
	fmt.Fprintf(w, "  %s list\n", appName)
	fmt.Fprintf(w, "  %s configure mybot\n", appName)
	fmt.Fprintf(w, "  %s delete mybot\n", appName)
}

func runCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "Instance name")
	dashPort := fs.Int("port", 0, "Host port to map to container 18789")
	canvasPort := fs.Int("canvas-port", 0, "Host port to map to container 18793 (optional)")
	noCanvas := fs.Bool("no-canvas", false, "Do not expose canvas port")
	image := fs.String("image", defaultImageTag, "Docker image tag")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if err := ensureDockerAvailable(); err != nil {
		return err
	}
	st, err := loadStore()
	if err != nil {
		return err
	}

	in := bufio.NewReader(os.Stdin)

	if strings.TrimSpace(*name) == "" {
		v, err := promptString(in, os.Stdout, "Instance name")
		if err != nil {
			return err
		}
		*name = v
	}
	if err := validateInstanceName(*name); err != nil {
		return err
	}
	if _, ok := st.Instances[*name]; ok {
		return fmt.Errorf("instance already exists: %s", *name)
	}

	if *dashPort == 0 {
		v, err := promptInt(in, os.Stdout, "Host dashboard port (maps to 18789)")
		if err != nil {
			return err
		}
		*dashPort = v
	}
	if err := validatePort(*dashPort); err != nil {
		return fmt.Errorf("dashboard port: %w", err)
	}

	exposeCanvas := !*noCanvas
	if *noCanvas == false && *canvasPort == 0 {
		// Interactive question; keep it explicit.
		yn, err := promptYesNo(in, os.Stdout, "Expose canvas port too? (used by some node webviews)", true)
		if err != nil {
			return err
		}
		exposeCanvas = yn
	}
	if exposeCanvas {
		if *canvasPort == 0 {
			hint := ""
			if *dashPort > 0 && *dashPort <= 65531 {
				hint = fmt.Sprintf(" (common choice: %d)", *dashPort+4)
			}
			v, err := promptInt(in, os.Stdout, "Host canvas port (maps to 18793)"+hint)
			if err != nil {
				return err
			}
			*canvasPort = v
		}
		if err := validatePort(*canvasPort); err != nil {
			return fmt.Errorf("canvas port: %w", err)
		}
		if *canvasPort == *dashPort {
			return errors.New("canvas port must differ from dashboard port")
		}
	} else {
		*canvasPort = 0
	}

	// Check for port collisions with known instances.
	if err := ensurePortsFree(st, *dashPort, *canvasPort); err != nil {
		return err
	}
	// Best-effort check against the OS.
	if err := ensurePortFreeOnHost(*dashPort); err != nil {
		return err
	}
	if *canvasPort != 0 {
		if err := ensurePortFreeOnHost(*canvasPort); err != nil {
			return err
		}
	}

	if err := ensureImage(*image); err != nil {
		return err
	}

	token, err := randomToken(32)
	if err != nil {
		return err
	}

	containerName := "openclaw-" + *name
	volumeName := "openclaw-" + *name + "-state"

	if err := dockerVolumeCreate(volumeName); err != nil {
		return err
	}
	if err := dockerInitStateVolume(volumeName); err != nil {
		_ = dockerVolumeRemove(volumeName)
		return err
	}

	createdAt := time.Now().UTC()

	runArgs := []string{
		"run", "-d",
		"--name", containerName,
		"--label", "com.openclaw.manager=1",
		"--label", "com.openclaw.instance.name=" + *name,
		"--label", "com.openclaw.instance.created=" + createdAt.Format(time.RFC3339),
		"-e", "OPENCLAW_GATEWAY_TOKEN=" + token,
		"-p", fmt.Sprintf("%d:%d", *dashPort, containerPortUI),
		"-v", volumeName + ":/home/node/.openclaw",
	}
	if *canvasPort != 0 {
		runArgs = append(runArgs, "-p", fmt.Sprintf("%d:%d", *canvasPort, containerPortCvs))
	}
	runArgs = append(runArgs, *image)

	out, _, err := runDocker(runArgs...)
	if err != nil {
		// If container failed to start, cleanup volume best-effort.
		_ = dockerVolumeRemove(volumeName)
		return err
	}
	containerID := strings.TrimSpace(out)

	inst := Instance{
		Name:          *name,
		Container:     containerName,
		Image:         *image,
		DashboardPort: *dashPort,
		CanvasPort:    *canvasPort,
		Token:         token,
		CreatedAt:     createdAt,
	}
	st.Instances[*name] = inst
	if err := saveStore(st); err != nil {
		return err
	}

	fmt.Printf("Created instance %q\n", *name)
	fmt.Printf("- Container: %s (%s)\n", containerName, shortID(containerID))
	fmt.Printf("- Dashboard: http://127.0.0.1:%d/ (token required)\n", *dashPort)
	if *canvasPort != 0 {
		fmt.Printf("- Canvas:    http://127.0.0.1:%d/__openclaw__/canvas/\n", *canvasPort)
	}
	fmt.Printf("- Token:     %s\n", token)

	cfgNow, err := promptYesNo(in, os.Stdout, "Configure this instance now?", false)
	if err != nil {
		return err
	}
	if cfgNow {
		fmt.Println("Launching onboarding wizard inside the container...")
		if err := dockerChownStateDir(containerName); err != nil {
			return err
		}
		if err := dockerExecInteractive(containerName, "openclaw", "onboard"); err != nil {
			return err
		}
		fmt.Println("Onboarding finished.")
	}

	return nil
}

func runList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := ensureDockerAvailable(); err != nil {
		return err
	}
	st, err := loadStore()
	if err != nil {
		return err
	}
	if len(st.Instances) == 0 {
		fmt.Println("No instances.")
		return nil
	}

	names := make([]string, 0, len(st.Instances))
	for k := range st.Instances {
		names = append(names, k)
	}
	sort.Strings(names)

	type row struct {
		Name    string
		ID      string
		Status  string
		Dash    int
		Canvas  int
		Created string
	}
	rows := make([]row, 0, len(names))
	for _, n := range names {
		inst := st.Instances[n]
		id, status, err := dockerContainerStatus(inst.Container)
		if err != nil {
			id = "-"
			status = "missing"
		}
		created := inst.CreatedAt.UTC().Format(time.RFC3339)
		rows = append(rows, row{Name: n, ID: shortID(id), Status: status, Dash: inst.DashboardPort, Canvas: inst.CanvasPort, Created: created})
	}

	// Simple table.
	fmt.Printf("%-16s %-12s %-10s %-10s %-10s %-20s\n", "NAME", "ID", "STATUS", "DASH", "CANVAS", "CREATED")
	for _, r := range rows {
		c := "-"
		if r.Canvas != 0 {
			c = strconv.Itoa(r.Canvas)
		}
		fmt.Printf("%-16s %-12s %-10s %-10d %-10s %-20s\n", r.Name, r.ID, r.Status, r.Dash, c, r.Created)
	}
	return nil
}

func runConfigure(args []string) error {
	fs := flag.NewFlagSet("configure", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	shell := fs.Bool("shell", false, "Attach a shell instead of running onboard")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return fmt.Errorf("usage: %s configure [--shell] <name>", appName)
	}
	name := rest[0]

	if err := ensureDockerAvailable(); err != nil {
		return err
	}
	st, err := loadStore()
	if err != nil {
		return err
	}
	inst, ok := st.Instances[name]
	if !ok {
		return fmt.Errorf("unknown instance: %s", name)
	}
	if _, status, err := dockerContainerStatus(inst.Container); err != nil || status == "missing" {
		return fmt.Errorf("container not found: %s", inst.Container)
	}
	if status, _ := dockerContainerState(inst.Container); status != "running" {
		return fmt.Errorf("container is not running: %s", inst.Container)
	}

	if *shell {
		fmt.Printf("Attaching shell to %q. Exit to return.\n", name)
		if err := dockerChownStateDir(inst.Container); err != nil {
			return err
		}
		if err := dockerExecInteractive(inst.Container, "bash"); err != nil {
			return err
		}
		fmt.Println("Shell exited.")
		return nil
	}

	fmt.Printf("Running onboarding wizard for %q.\n", name)
	if err := dockerChownStateDir(inst.Container); err != nil {
		return err
	}
	if err := dockerExecInteractive(inst.Container, "openclaw", "onboard"); err != nil {
		return err
	}
	fmt.Println("Onboarding finished.")
	return nil
}

func runDelete(args []string) error {
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	force := fs.Bool("force", false, "Skip confirmation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return fmt.Errorf("usage: %s delete [--force] <name>", appName)
	}
	name := rest[0]

	if err := ensureDockerAvailable(); err != nil {
		return err
	}
	st, err := loadStore()
	if err != nil {
		return err
	}
	inst, ok := st.Instances[name]
	if !ok {
		return fmt.Errorf("unknown instance: %s", name)
	}

	volumeName := "openclaw-" + name + "-state"

	if !*force {
		in := bufio.NewReader(os.Stdin)
		fmt.Printf("This will stop and delete %q, and delete its data volume (%s).\n", name, volumeName)
		typed, err := promptString(in, os.Stdout, "Type the instance name to confirm")
		if err != nil {
			return err
		}
		if typed != name {
			return errors.New("confirmation did not match; aborted")
		}
	}

	_ = dockerContainerStop(inst.Container, 15*time.Second)
	if err := dockerContainerRemove(inst.Container); err != nil {
		return err
	}
	if err := dockerVolumeRemove(volumeName); err != nil {
		return err
	}

	delete(st.Instances, name)
	if err := saveStore(st); err != nil {
		return err
	}

	fmt.Printf("Deleted instance %q\n", name)
	return nil
}

// --- store ---

func mustStorePath() string {
	p, err := storePath()
	if err != nil {
		return "(unknown)"
	}
	return p
}

func storePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".openclaw-manager", "instances.json"), nil
}

func loadStore() (*Store, error) {
	p, err := storePath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Store{Instances: map[string]Instance{}}, nil
		}
		return nil, err
	}
	var st Store
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("parse store: %w", err)
	}
	if st.Instances == nil {
		st.Instances = map[string]Instance{}
	}
	return &st, nil
}

func saveStore(st *Store) error {
	p, err := storePath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// --- docker helpers ---

func ensureDockerAvailable() error {
	_, _, err := runDocker("version")
	if err != nil {
		return errors.New("docker is not available (is Docker running?)")
	}
	return nil
}

func runDocker(args ...string) (string, string, error) {
	cmd := exec.Command("docker", args...)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = err.Error()
		}
		return outBuf.String(), errBuf.String(), fmt.Errorf("docker %s: %s", strings.Join(args, " "), msg)
	}
	return outBuf.String(), errBuf.String(), nil
}

func dockerExecInteractive(container string, cmdAndArgs ...string) error {
	args := append([]string{"exec", "-it", container}, cmdAndArgs...)
	cmd := exec.Command("docker", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func dockerVolumeCreate(name string) error {
	_, _, err := runDocker("volume", "create", name)
	return err
}

func dockerInitStateVolume(volumeName string) error {
	// Named Docker volumes are typically owned by root by default.
	// Our OpenClaw container runs as the non-root "node" user (uid 1000),
	// so we must ensure it can write to the state dir.
	_, _, err := runDocker(
		"run", "--rm",
		"-u", "0:0",
		"-v", volumeName+":/home/node/.openclaw",
		"node:22-bookworm-slim",
		"sh", "-lc",
		"mkdir -p /home/node/.openclaw && chown -R 1000:1000 /home/node/.openclaw",
	)
	return err
}

func dockerVolumeRemove(name string) error {
	_, _, err := runDocker("volume", "rm", "-f", name)
	return err
}

func dockerContainerStop(name string, timeout time.Duration) error {
	secs := int(timeout.Seconds())
	_, _, err := runDocker("stop", "-t", strconv.Itoa(secs), name)
	return err
}

func dockerContainerRemove(name string) error {
	_, _, err := runDocker("rm", "-f", name)
	return err
}

func dockerChownStateDir(container string) error {
	// Best-effort permissions repair for existing instances.
	_, _, err := runDocker(
		"exec",
		"-u", "0:0",
		container,
		"sh", "-lc",
		"mkdir -p /home/node/.openclaw && chown -R 1000:1000 /home/node/.openclaw",
	)
	return err
}

func dockerContainerStatus(container string) (id string, status string, err error) {
	// Use inspect to avoid formatting quirks.
	out, _, err := runDocker("inspect", container, "--format", "{{.Id}}\n{{.State.Status}}")
	if err != nil {
		return "", "missing", err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) >= 2 {
		return strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1]), nil
	}
	if len(lines) == 1 {
		return strings.TrimSpace(lines[0]), "unknown", nil
	}
	return "", "unknown", nil
}

func dockerContainerState(container string) (string, error) {
	out, _, err := runDocker("inspect", container, "--format", "{{.State.Status}}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func ensureImage(tag string) error {
	_, _, err := runDocker("image", "inspect", tag)
	if err == nil {
		return nil
	}

	fmt.Printf("Building Docker image %s...\n", tag)
	if _, err2 := os.Stat(dockerfilePath); err2 == nil {
		_, _, err = runDocker("build", "-t", tag, "-f", dockerfilePath, ".")
		return err
	}

	// When installed via `go install`, the Dockerfile isn't present on disk.
	// Use the embedded Dockerfile and build from a temporary context.
	dockerfile, err := embeddedDockerfileFS.ReadFile(dockerfilePath)
	if err != nil {
		return fmt.Errorf("missing %s (needed to build %s)", dockerfilePath, tag)
	}
	ctxDir, err := os.MkdirTemp("", "clawpods-dockerctx-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(ctxDir)

	tmpDockerfile := filepath.Join(ctxDir, "Dockerfile")
	if err := os.WriteFile(tmpDockerfile, dockerfile, 0o600); err != nil {
		return err
	}

	_, _, err = runDocker("build", "-t", tag, "-f", tmpDockerfile, ctxDir)
	return err
}

// --- prompts + validation ---

func promptString(r *bufio.Reader, w io.Writer, label string) (string, error) {
	for {
		fmt.Fprintf(w, "%s: ", label)
		s, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		return s, nil
	}
}

func promptInt(r *bufio.Reader, w io.Writer, label string) (int, error) {
	for {
		fmt.Fprintf(w, "%s: ", label)
		s, err := r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			fmt.Fprintln(w, "Please enter a number.")
			continue
		}
		return n, nil
	}
}

func promptYesNo(r *bufio.Reader, w io.Writer, label string, def bool) (bool, error) {
	defStr := "y"
	if !def {
		defStr = "n"
	}
	for {
		fmt.Fprintf(w, "%s [y/n] (default %s): ", label, defStr)
		s, err := r.ReadString('\n')
		if err != nil {
			return false, err
		}
		s = strings.TrimSpace(strings.ToLower(s))
		switch s {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Fprintln(w, "Please answer y or n.")
		}
	}
}

func validateInstanceName(name string) error {
	if name == "" {
		return errors.New("empty")
	}
	if len(name) > 48 {
		return errors.New("too long (max 48 chars)")
	}
	for _, ch := range name {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			continue
		}
		return fmt.Errorf("invalid character %q (allowed: a-z A-Z 0-9 _ -)", ch)
	}
	return nil
}

func validatePort(p int) error {
	if p < 1 || p > 65535 {
		return errors.New("must be 1..65535")
	}
	return nil
}

func ensurePortsFree(st *Store, dash, canvas int) error {
	for _, inst := range st.Instances {
		if inst.DashboardPort == dash {
			return fmt.Errorf("dashboard port %d is already used by %q", dash, inst.Name)
		}
		if canvas != 0 && inst.DashboardPort == canvas {
			return fmt.Errorf("canvas port %d is already used by %q (dashboard)", canvas, inst.Name)
		}
		if inst.CanvasPort != 0 {
			if inst.CanvasPort == dash {
				return fmt.Errorf("dashboard port %d is already used by %q (canvas)", dash, inst.Name)
			}
			if canvas != 0 && inst.CanvasPort == canvas {
				return fmt.Errorf("canvas port %d is already used by %q", canvas, inst.Name)
			}
		}
	}
	return nil
}

func ensurePortFreeOnHost(p int) error {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		// Try :port as fallback.
		l2, err2 := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err2 != nil {
			return fmt.Errorf("port %d appears to be in use", p)
		}
		_ = l2.Close()
		return nil
	}
	_ = l.Close()
	return nil
}

func randomToken(nbytes int) (string, error) {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// --- misc ---

func must(err error) {
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, err.Error())
	os.Exit(1)
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 12 {
		return id[:12]
	}
	if id == "" {
		return "-"
	}
	return id
}
