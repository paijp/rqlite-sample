package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const cloneNewNet = 0x40000000

// pod is the state the helper keeps for one cluster pod.
type pod struct {
	cluster string
	pid     int    // pid of the infra container (holds the netns)
	netns   uint64 // inode of the netns
	ln      *os.File
}

type helper struct {
	mu       sync.Mutex
	pods     map[string]*pod // by cluster
	relayUID int
	subs     map[*net.UnixConn]bool // relays waiting for listeners
}

func runHelper(args []string) error {
	fs := flag.NewFlagSet("helper", flag.ExitOnError)
	sock := fs.String("sock", "/run/rqrelay/helper.sock", "unix socket for the relay")
	relayUser := fs.String("user", "rqrelay", "user the relay runs as")
	interval := fs.Duration("interval", 2*time.Second, "pod poll interval")
	fs.Parse(args)

	u, err := user.Lookup(*relayUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)

	h := &helper{pods: map[string]*pod{}, relayUID: uid, subs: map[*net.UnixConn]bool{}}

	os.MkdirAll(dirOf(*sock), 0750)
	os.Chown(dirOf(*sock), 0, gid)
	os.Remove(*sock)
	l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: *sock, Net: "unixpacket"})
	if err != nil {
		return err
	}
	os.Chown(*sock, 0, gid)
	os.Chmod(*sock, 0660)

	go func() {
		for {
			h.scan()
			time.Sleep(*interval)
		}
	}()
	log.Printf("helper: listening on %s for uid %d", *sock, uid)
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return err
		}
		go h.serve(c)
	}
}

func dirOf(p string) string {
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "."
}

// scan finds the cluster pods and (re)prepares any whose netns is new.
func (h *helper) scan() {
	found, err := listPods()
	if err != nil {
		log.Printf("helper: list pods: %v", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for cluster, pid := range found {
		ino, err := netnsInode(pid)
		if err != nil {
			continue
		}
		p := h.pods[cluster]
		if p != nil && p.netns == ino {
			continue
		}
		ln, err := preparePod(pid)
		if err != nil {
			log.Printf("helper: %s: prepare: %v", cluster, err)
			continue
		}
		if p != nil && p.ln != nil {
			p.ln.Close()
		}
		h.pods[cluster] = &pod{cluster: cluster, pid: pid, netns: ino, ln: ln}
		log.Printf("helper: %s: ready (pid %d netns %d)", cluster, pid, ino)
		for c := range h.subs {
			if err := sendListener(c, cluster, ino, ln); err != nil {
				c.Close()
				delete(h.subs, c)
			}
		}
	}
	for cluster, p := range h.pods {
		if _, ok := found[cluster]; !ok {
			p.ln.Close()
			delete(h.pods, cluster)
			log.Printf("helper: %s: gone", cluster)
			for c := range h.subs {
				fmt.Fprintf(c, "{\"op\":\"gone\",\"cluster\":%q}\n", cluster)
			}
		}
	}
}

// listPods returns cluster name -> pid of the pod's infra container.
func listPods() (map[string]int, error) {
	out, err := exec.Command("podman", "pod", "ps", "-q", "--filter", "label=rqcluster").Output()
	if err != nil {
		return nil, err
	}
	res := map[string]int{}
	for _, id := range strings.Fields(string(out)) {
		js, err := exec.Command("podman", "pod", "inspect", id).Output()
		if err != nil {
			continue
		}
		var arr []struct {
			Labels           map[string]string
			InfraContainerID string
		}
		if json.Unmarshal(js, &arr) != nil {
			var one struct {
				Labels           map[string]string
				InfraContainerID string
			}
			if json.Unmarshal(js, &one) != nil {
				continue
			}
			arr = append(arr, one)
		}
		for _, p := range arr {
			name := p.Labels["rqcluster"]
			if !clusterName.MatchString(name) || p.InfraContainerID == "" {
				log.Printf("helper: pod %s: bad label rqcluster=%q", id, name)
				continue
			}
			o, err := exec.Command("podman", "inspect", "-f", "{{.State.Pid}}", p.InfraContainerID).Output()
			if err != nil {
				continue
			}
			pid, _ := strconv.Atoi(strings.TrimSpace(string(o)))
			if pid <= 0 {
				continue
			}
			if _, dup := res[name]; dup {
				log.Printf("helper: two pods claim cluster %s; ignoring %s", name, id)
				continue
			}
			res[name] = pid
		}
	}
	return res, nil
}

func netnsInode(pid int) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(fmt.Sprintf("/proc/%d/ns/net", pid), &st); err != nil {
		return 0, err
	}
	return st.Ino, nil
}

// inNetns runs f on an OS thread switched into pid's network namespace.
// Sockets created by f stay in that namespace after the thread switches back.
func inNetns(pid int, f func() error) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		self, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			errc <- err
			runtime.UnlockOSThread()
			return
		}
		defer self.Close()
		target, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
		if err != nil {
			errc <- err
			runtime.UnlockOSThread()
			return
		}
		defer target.Close()
		if err := setns(target); err != nil {
			errc <- err
			runtime.UnlockOSThread()
			return
		}
		ferr := f()
		if err := setns(self); err != nil {
			// The thread is stuck in the pod's netns: keep it locked so
			// that Go discards it when this goroutine ends.
			errc <- fmt.Errorf("setns back: %v", err)
			return
		}
		runtime.UnlockOSThread()
		errc <- ferr
	}()
	return <-errc
}

func setns(f *os.File) error {
	_, _, e := syscall.RawSyscall(sysSetns, f.Fd(), cloneNewNet, 0)
	if e != 0 {
		return e
	}
	return nil
}

// preparePod sets up the route and the redirect rule inside the pod and
// returns the listening socket created there.
func preparePod(pid int) (*os.File, error) {
	ns := []string{"-t", strconv.Itoa(pid), "-n"}
	run := func(a ...string) error {
		out, err := exec.Command("nsenter", append(ns, a...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %v: %s", strings.Join(a, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// Without a route the connect fails before netfilter sees it. The
	// source must be given: otherwise connections leave from 0.0.0.0, the
	// handshake completes but data segments are lost.
	if err := run("ip", "route", "replace", "default", "dev", "lo", "src", "127.0.0.1"); err != nil {
		return nil, err
	}
	rules := fmt.Sprintf(`table ip rqrelay
delete table ip rqrelay
table ip rqrelay {
	chain out {
		type nat hook output priority -100;
		ip daddr != 127.0.0.0/8 tcp dport %d redirect to :%d
	}
}
`, raftPort, redirectPort)
	cmd := exec.Command("nsenter", append(ns, "nft", "-f", "-")...)
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("nft: %v: %s", err, strings.TrimSpace(string(out)))
	}
	var f *os.File
	err := inNetns(pid, func() error {
		lc := net.ListenConfig{}
		l, err := lc.Listen(context.Background(), "tcp4", fmt.Sprintf("127.0.0.1:%d", redirectPort))
		if err != nil {
			return err
		}
		f, err = l.(*net.TCPListener).File()
		l.Close()
		return err
	})
	return f, err
}

// serve handles one connection from the relay. The first line says what
// the relay wants: "WATCH" (receive the listeners, now and on change) or
// "DIAL <cluster>" (receive one connection to 127.0.0.1:4002 in the pod).
func (h *helper) serve(c *net.UnixConn) {
	if !h.peerAllowed(c) {
		c.Close()
		return
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		c.Close()
		return
	}
	f := strings.Fields(line)
	switch {
	case len(f) == 1 && f[0] == "WATCH":
		h.mu.Lock()
		for _, p := range h.pods {
			if err := sendListener(c, p.cluster, p.netns, p.ln); err != nil {
				h.mu.Unlock()
				c.Close()
				return
			}
		}
		h.subs[c] = true
		h.mu.Unlock()
		// Keep the connection; the relay never writes again. When it
		// closes, drop it.
		buf := make([]byte, 1)
		c.Read(buf)
		h.mu.Lock()
		delete(h.subs, c)
		h.mu.Unlock()
		c.Close()
	case len(f) == 2 && f[0] == "DIAL":
		defer c.Close()
		h.mu.Lock()
		p := h.pods[f[1]]
		h.mu.Unlock()
		if p == nil {
			fmt.Fprintf(c, "{\"err\":\"no such cluster\"}\n")
			return
		}
		var conn *os.File
		err := inNetns(p.pid, func() error {
			d := net.Dialer{Timeout: 3 * time.Second}
			nc, err := d.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", raftPort))
			if err != nil {
				return err
			}
			conn, err = nc.(*net.TCPConn).File()
			nc.Close()
			return err
		})
		if err != nil {
			fmt.Fprintf(c, "{\"err\":%q}\n", err.Error())
			return
		}
		defer conn.Close()
		msg, _ := json.Marshal(map[string]any{"op": "conn", "cluster": p.cluster})
		c.WriteMsgUnix(append(msg, '\n'), syscall.UnixRights(int(conn.Fd())), nil)
	default:
		c.Close()
	}
}

func (h *helper) peerAllowed(c *net.UnixConn) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var cred *syscall.Ucred
	raw.Control(func(fd uintptr) {
		cred, err = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil || cred == nil {
		return false
	}
	if int(cred.Uid) != h.relayUID && cred.Uid != 0 {
		log.Printf("helper: refused uid %d", cred.Uid)
		return false
	}
	return true
}

func sendListener(c *net.UnixConn, cluster string, netns uint64, ln *os.File) error {
	msg, _ := json.Marshal(map[string]any{"op": "listen", "cluster": cluster, "netns": netns})
	_, _, err := c.WriteMsgUnix(append(msg, '\n'), syscall.UnixRights(int(ln.Fd())), nil)
	return err
}
