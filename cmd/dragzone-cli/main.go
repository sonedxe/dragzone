// Command dragzone-cli is a headless DragZone node. It exercises the exact
// same engine as the desktop application and speaks newline-delimited JSON on
// stdin/stdout. It is used for real multi-process end-to-end tests, benchmarks,
// scripting, and as a compact reference for future mobile clients.
//
// Usage:
//
//	dragzone-cli run [flags]
//
// It prints JSON event lines on stdout. Commands are JSON objects on stdin:
//
//	{"cmd":"send","to":"<peer id or name>","paths":["/abs/file"]}
//	{"cmd":"accept","transfer_id":"..."}   {"cmd":"reject","transfer_id":"..."}
//	{"cmd":"cancel","transfer_id":"..."}   {"cmd":"peers"}
//	{"cmd":"pair","peer":"<id or name>"}   {"cmd":"pair_respond","session_id":"...","approve":true}
//	{"cmd":"state"}                        {"cmd":"quit"}
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"dragzone/internal/config"
	"dragzone/internal/engine"
	"dragzone/internal/version"
)

type printer struct {
	mu sync.Mutex
	w  *os.File
}

func (p *printer) emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	p.mu.Lock()
	_, _ = p.w.Write(append(b, '\n'))
	p.mu.Unlock()
}

func (p *printer) emitEvent(name string, kv map[string]any) {
	m := map[string]any{"event": name}
	for k, v := range kv {
		m[k] = v
	}
	p.emit(m)
}

func usage() {
	fmt.Fprintf(os.Stderr, `DragZone CLI %s — headless DragZone node (JSON lines on stdin/stdout)

Commands:
  run       Run a node (see "run -h" for flags)
  version   Print the version

Flags for "run":
`, version.Version)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		os.Exit(runCmd(os.Args[2:]))
	case "version", "--version", "-version":
		fmt.Printf("dragzone-cli %s (protocol %d)\n", version.Version, version.ProtocolVersion)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

type runFlags struct {
	configDir         string
	name              string
	downloadDir       string
	listen            string
	port              int
	discoveryPort     int
	noMDNS            bool
	noUDP             bool
	policy            string
	autoAcceptTrusted bool
	progress          bool
}

func runCmd(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var f runFlags
	fs.StringVar(&f.configDir, "config-dir", "", "configuration directory (default: OS config dir/DragZone or DRAGZONE_CONFIG_DIR)")
	fs.StringVar(&f.name, "name", "", "device name to display to peers (persisted)")
	fs.StringVar(&f.downloadDir, "download-dir", "", "folder for received files (persisted)")
	fs.StringVar(&f.listen, "listen", "", "TCP listen host (default: all interfaces)")
	fs.IntVar(&f.port, "port", 0, "TCP transfer port (persisted)")
	fs.IntVar(&f.discoveryPort, "discovery-port", 0, "UDP discovery port (default 47834 or DRAGZONE_DISCOVERY_PORT)")
	fs.BoolVar(&f.noMDNS, "no-mdns", false, "disable mDNS discovery")
	fs.BoolVar(&f.noUDP, "no-udp", false, "disable UDP broadcast discovery")
	fs.StringVar(&f.policy, "policy", "ask", "incoming offer policy: ask | accept | reject")
	fs.BoolVar(&f.autoAcceptTrusted, "auto-accept-trusted", false, "automatically accept offers from trusted devices (persisted)")
	fs.BoolVar(&f.progress, "progress", false, "print all transfer progress updates, not only state changes")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if f.policy != "ask" && f.policy != "accept" && f.policy != "reject" {
		fmt.Fprintf(os.Stderr, "invalid --policy %q (want ask, accept, or reject)\n", f.policy)
		return 2
	}

	// Apply flag overrides to the persisted config before starting the engine.
	store, err := config.Load(f.configDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		return 1
	}
	if f.name != "" {
		if _, err := store.Update(func(c *config.Config) error { c.DeviceName = f.name; return nil }); err != nil {
			fmt.Fprintf(os.Stderr, "name: %v\n", err)
			return 1
		}
	}
	if f.downloadDir != "" {
		if _, err := store.Update(func(c *config.Config) error { c.DownloadDir = f.downloadDir; return nil }); err != nil {
			fmt.Fprintf(os.Stderr, "download-dir: %v\n", err)
			return 1
		}
	}
	if f.port != 0 {
		if _, err := store.Update(func(c *config.Config) error { c.Port = f.port; return nil }); err != nil {
			fmt.Fprintf(os.Stderr, "port: %v\n", err)
			return 1
		}
	}
	if f.autoAcceptTrusted {
		if _, err := store.Update(func(c *config.Config) error { c.AutoAcceptTrusted = true; return nil }); err != nil {
			fmt.Fprintf(os.Stderr, "auto-accept-trusted: %v\n", err)
			return 1
		}
	}

	out := &printer{w: os.Stdout}

	var nodePtr atomic.Pointer[engine.Node]
	var (
		mu        sync.Mutex
		lastState = map[string]string{}
		lastPrint = map[string]time.Time{}
	)
	onEvent := func(ev engine.Event) {
		switch ev.Type {
		case engine.EventPeers:
			out.emitEvent("peers", map[string]any{"peers": ev.Data})
		case engine.EventStatus:
			out.emitEvent("status", map[string]any{"status": ev.Data})
		case engine.EventConfig:
			out.emitEvent("config", map[string]any{"config": ev.Data})
		case engine.EventTrusted:
			out.emitEvent("trusted", map[string]any{"trusted": ev.Data})
		case engine.EventOffer:
			o := ev.Data.(engine.OfferView)
			out.emitEvent("offer", map[string]any{"offer": o})
			switch f.policy {
			case "accept":
				go func(n *engine.Node, id string) { _ = n.RespondOffer(id, true) }(nodePtr.Load(), o.TransferID)
			case "reject":
				go func(n *engine.Node, id string) { _ = n.RespondOffer(id, false) }(nodePtr.Load(), o.TransferID)
			}
		case engine.EventOfferClose:
			out.emitEvent("offer_closed", map[string]any{"offer_closed": ev.Data})
		case engine.EventPairPrompt:
			out.emitEvent("pair_prompt", map[string]any{"pair_prompt": ev.Data})
		case engine.EventPairClosed:
			out.emitEvent("pair_closed", map[string]any{"pair_closed": ev.Data})
		case engine.EventTransfer:
			t := ev.Data.(engine.Transfer)
			mu.Lock()
			stateChanged := lastState[t.ID] != t.State
			// Print all state changes, terminal updates, and (optionally) throttled progress.
			shouldPrint := stateChanged || engine.IsTerminalState(t.State) || f.progress
			if shouldPrint && !stateChanged && time.Since(lastPrint[t.ID]) < 200*time.Millisecond {
				shouldPrint = false
			}
			if shouldPrint {
				lastState[t.ID] = t.State
				lastPrint[t.ID] = time.Now()
			}
			mu.Unlock()
			if shouldPrint {
				out.emitEvent("transfer", map[string]any{"transfer": t})
			}
		}
	}

	node, err := engine.New(engine.Options{
		ConfigDir:     f.configDir,
		AppVersion:    version.Version,
		ListenHost:    f.listen,
		DiscoveryPort: f.discoveryPort,
		NoMDNS:        f.noMDNS,
		NoUDP:         f.noUDP,
		OnEvent:       onEvent,
		Logf:          func(format string, args ...any) { fmt.Fprintf(os.Stderr, "log: "+format+"\n", args...) },
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "engine: %v\n", err)
		return 1
	}
	nodePtr.Store(node)
	defer node.Close()

	st := node.Status()
	out.emitEvent("ready", map[string]any{
		"device":       node.DeviceInfo(),
		"status":       st,
		"config":       node.Store().Config(),
		"platform":     engine.PlatformName(runtime.GOOS),
		"version":      version.Version,
		"capabilities": []string{"resume-v1", "pair-v1"},
	})

	// Signal handling: shut down cleanly.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		node.Close()
		os.Exit(0)
	}()

	// Command loop on stdin. EOF ends command processing but keeps the node
	// running until a signal arrives.
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var cmd struct {
			Cmd        string   `json:"cmd"`
			To         string   `json:"to"`
			Addr       string   `json:"addr"`
			Paths      []string `json:"paths"`
			TransferID string   `json:"transfer_id"`
			Peer       string   `json:"peer"`
			SessionID  string   `json:"session_id"`
			Approve    bool     `json:"approve"`
		}
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			out.emitEvent("error", map[string]any{"message": "invalid command JSON: " + err.Error()})
			continue
		}
		switch cmd.Cmd {
		case "send":
			peer, err := resolvePeer(node, cmd.To)
			if err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "send"})
				continue
			}
			ids, err := node.SendFiles(peer.ID, cmd.Paths)
			if err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "send"})
				continue
			}
			out.emitEvent("sent", map[string]any{"ids": ids, "to": peer.ID})
		case "accept", "reject":
			if err := node.RespondOffer(cmd.TransferID, cmd.Cmd == "accept"); err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": cmd.Cmd})
				continue
			}
			out.emitEvent("responded", map[string]any{"transfer_id": cmd.TransferID, "accept": cmd.Cmd == "accept"})
		case "cancel":
			if err := node.CancelTransfer(cmd.TransferID); err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "cancel"})
				continue
			}
			out.emitEvent("cancelled", map[string]any{"transfer_id": cmd.TransferID})
		case "connect":
			peer, err := node.ConnectByAddress(cmd.Addr)
			if err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "connect"})
				continue
			}
			out.emitEvent("connected", map[string]any{"peer": peer})
		case "peers":
			out.emitEvent("peers", map[string]any{"peers": node.Peers()})
		case "pair":
			peer, err := resolvePeer(node, cmd.Peer)
			if err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "pair"})
				continue
			}
			sid, err := node.StartPairing(peer.ID)
			if err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "pair"})
				continue
			}
			out.emitEvent("pair_started", map[string]any{"session_id": sid, "peer_id": peer.ID})
		case "pair_respond":
			if err := node.RespondPair(cmd.SessionID, cmd.Approve); err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "pair_respond"})
				continue
			}
			out.emitEvent("pair_responded", map[string]any{"session_id": cmd.SessionID, "approve": cmd.Approve})
		case "untrust":
			if err := node.UntrustPeer(cmd.Peer); err != nil {
				out.emitEvent("error", map[string]any{"message": err.Error(), "cmd": "untrust"})
				continue
			}
			out.emitEvent("untrusted", map[string]any{"peer_id": cmd.Peer})
		case "state":
			out.emitEvent("state", map[string]any{"state": node.GetState()})
		case "quit":
			node.Close()
			return 0
		default:
			out.emitEvent("error", map[string]any{"message": "unknown command " + cmd.Cmd})
		}
	}
	// Keep running until interrupted (stdin EOF is not a shutdown request).
	<-sigCh
	return 0
}

// resolvePeer matches a peer by full device ID, exact name, or unambiguous
// name prefix / short ID.
func resolvePeer(node *engine.Node, ref string) (engine.Peer, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return engine.Peer{}, errors.New("missing peer reference")
	}
	peers := node.Peers()
	for _, p := range peers {
		if strings.EqualFold(p.ID, ref) {
			return p, nil
		}
	}
	lower := strings.ToLower(ref)
	var matches []engine.Peer
	for _, p := range peers {
		if strings.ToLower(p.Name) == lower || strings.EqualFold(p.ShortID, ref) || strings.HasPrefix(strings.ToLower(p.ID), lower) {
			matches = append(matches, p)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return engine.Peer{}, fmt.Errorf("peer reference %q is ambiguous (%d matches)", ref, len(matches))
	}
	return engine.Peer{}, fmt.Errorf("peer %q not found among %d nearby device(s)", ref, len(peers))
}
