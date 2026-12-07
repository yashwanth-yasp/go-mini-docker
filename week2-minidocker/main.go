package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Usage:
//   sudo go run main.go run /bin/sh
//   sudo CIP=10.0.0.3 go run main.go run /bin/sh   (second container, different IP)

const (
	bridgeName = "minibr0"
	bridgeIP   = "10.0.0.1"
	subnet     = "10.0.0.0/24"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: sudo go run main.go run <cmd>")
		os.Exit(1)
	}
	switch os.Args[1] {
	case "run":
		run()
	case "child":
		child()
	default:
		panic("unknown command")
	}
}

//  helpers 

// sh runs a command and returns an error that includes its output.
func sh(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// ensureRule adds an iptables rule only if it is not already present.
func ensureRule(table, chain string, rule ...string) {
	check := append([]string{"-t", table, "-C", chain}, rule...)
	if exec.Command("iptables", check...).Run() == nil {
		return
	}
	add := append([]string{"-t", table, "-I", chain}, rule...)
	must(sh("iptables", add...))
}

//  host side 

// setupHostNetwork creates the bridge (a virtual switch) and NAT rules.
// It is idempotent: running it for every container is safe.
func setupHostNetwork() {
	if exec.Command("ip", "link", "show", bridgeName).Run() != nil {
		must(sh("ip", "link", "add", bridgeName, "type", "bridge"))
		must(sh("ip", "addr", "add", bridgeIP+"/24", "dev", bridgeName))
	}
	must(sh("ip", "link", "set", bridgeName, "up"))

	// Let the host kernel route packets between interfaces.
	must(os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644))

	// Rewrite container source IPs to the host's IP when leaving the bridge.
	ensureRule("nat", "POSTROUTING", "-s", subnet, "!", "-o", bridgeName, "-j", "MASQUERADE")
	// Make sure a restrictive FORWARD policy doesn't drop container traffic.
	ensureRule("filter", "FORWARD", "-i", bridgeName, "-j", "ACCEPT")
	ensureRule("filter", "FORWARD", "-o", bridgeName, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT")
}

func run() {
	fmt.Printf("[Host] Running %v as PID %d\n", os.Args[2:], os.Getpid())
	setupHostNetwork()

	ip := os.Getenv("CIP")
	if ip == "" {
		ip = "10.0.0.2"
	}

	// Unique interface names per run (Linux limits names to 15 chars).
	id := strconv.Itoa(os.Getpid())
	hostIf := "vh" + id
	peerIf := "vc" + id

	// Pipe used to tell the child "networking is ready, carry on".
	r, w, err := os.Pipe()
	must(err)

	cmd := exec.Command("/proc/self/exe", append([]string{"child"}, os.Args[2:]...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{r} // becomes fd 3 inside the child
	cmd.Env = append(os.Environ(), "CIP="+ip, "VETH="+peerIf)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS |
			syscall.CLONE_NEWPID |
			syscall.CLONE_NEWNS |
			syscall.CLONE_NEWNET, // new network namespace
	}

	// Start (not Run): we need the child's host PID before it continues.
	must(cmd.Start())
	r.Close()

	// Create the veth pair, push one end into the child's netns,
	// and plug the other end into the bridge.
	must(sh("ip", "link", "add", hostIf, "type", "veth", "peer", "name", peerIf))
	must(sh("ip", "link", "set", peerIf, "netns", strconv.Itoa(cmd.Process.Pid)))
	must(sh("ip", "link", "set", hostIf, "master", bridgeName))
	must(sh("ip", "link", "set", hostIf, "up"))

	// Closing the write end gives the child EOF, which unblocks it.
	w.Close()

	if err := cmd.Wait(); err != nil {
		fmt.Printf("Error running child: %v\n", err)
	}

	// Usually already gone (the peer died with the netns), but be safe.
	_ = exec.Command("ip", "link", "del", hostIf).Run()
}

//  container side 

func cg() {
	cgroups := "/sys/fs/cgroup"
	containerCg := filepath.Join(cgroups, "minidocker")
	os.Mkdir(containerCg, 0755)

	_ = os.WriteFile(filepath.Join(containerCg, "pids.max"), []byte("20"), 0700)
	_ = os.WriteFile(filepath.Join(containerCg, "memory.max"), []byte("52428800"), 0700)
	_ = os.WriteFile(filepath.Join(containerCg, "memory.swap.max"), []byte("0"), 0700)

	pid := strconv.Itoa(os.Getpid())
	if err := os.WriteFile(filepath.Join(containerCg, "cgroup.procs"), []byte(pid), 0700); err != nil {
		panic(err)
	}
}

// setupContainerNetwork runs BEFORE chroot, so it can use the host's `ip`.
func setupContainerNetwork() {
	ip := os.Getenv("CIP")
	peer := os.Getenv("VETH")

	must(sh("ip", "link", "set", "lo", "up"))
	must(sh("ip", "link", "set", peer, "name", "eth0"))
	must(sh("ip", "addr", "add", ip+"/24", "dev", "eth0"))
	must(sh("ip", "link", "set", "eth0", "up"))
	must(sh("ip", "route", "add", "default", "via", bridgeIP))
}

func setupOverlay() {
	pwd, err := os.Getwd()
	must(err)

	lower := filepath.Join(pwd, "rootfs")
	upper := filepath.Join(pwd, "overlay", "upper")
	work := filepath.Join(pwd, "overlay", "work")
	merged := filepath.Join(pwd, "overlay", "merged")

	os.MkdirAll(upper, 0755)
	os.MkdirAll(work, 0755)
	os.MkdirAll(merged, 0755)

	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lower, upper, work)
	if err := syscall.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		panic(fmt.Sprintf("Overlay mount failed: %v", err))
	}
}

func child() {
	fmt.Printf("[Container] Running %v inside namespaces as PID %d\n", os.Args[2:], os.Getpid())

	// 0. Block until the host has wired our veth into this namespace.
	sync := os.NewFile(3, "sync")
	_, _ = sync.Read(make([]byte, 1)) // returns EOF when parent closes the pipe
	sync.Close()

	// 1. Resource limits
	cg()

	// 2. Hostname
	must(syscall.Sethostname([]byte("my-mini-container")))

	// 3. Network (needs host binaries, so before chroot)
	setupContainerNetwork()

	// 4. Stop our mounts from propagating back to the host
	must(syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""))

	// 5. Copy-on-write filesystem
	setupOverlay()

	// 6. Chroot into the merged view
	must(syscall.Chroot("./overlay/merged"))
	must(os.Chdir("/"))

	// 7. Fresh /proc for this PID namespace
	must(syscall.Mount("proc", "proc", "proc", 0, ""))
	defer syscall.Unmount("proc", 0)

	// 8. Run the user's command
	cmd := exec.Command(os.Args[2], os.Args[3:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Printf("Execution error: %v\n", err)
		os.Exit(1)
	}
}