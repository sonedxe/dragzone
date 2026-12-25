package engine

import (
	"net"
	"sort"
	"strconv"
)

// Status returns the current network and storage status of the node.
func (n *Node) Status() Status {
	cfg := n.store.Config()
	addrs := n.listenerAddresses()
	primary := ""
	if len(addrs) > 0 {
		primary = addrs[0]
	}
	st := Status{
		Listening:      !n.isClosed(),
		Port:           n.port,
		RequestedPort:  n.requested,
		PortFallback:   n.portFallback,
		Addresses:      addrs,
		PrimaryAddress: primary,
		DownloadDir:    cfg.DownloadDir,
		PartialDir:     n.partialDirPath(),
		ConfigDir:      n.store.Dir(),
	}
	if n.disc != nil {
		st.Discovery = n.disc.Status()
		st.Discovery.DiscoveryPort = n.opts.DiscoveryPort
	}
	return st
}

// listenerAddresses enumerates the addresses other devices can use to reach
// this node, with the most likely LAN address first.
func (n *Node) listenerAddresses() []string {
	port := strconv.Itoa(n.port)
	if host := n.listenHost; host != "" && host != "0.0.0.0" && host != "::" {
		return []string{net.JoinHostPort(host, port)}
	}
	var broadcastIfaces []string
	var otherIfaces []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return []string{net.JoinHostPort("127.0.0.1", port)}
	}
	seen := map[string]bool{}
	add := func(dst *[]string, ip net.IP) {
		s := net.JoinHostPort(ip.String(), port)
		if seen[s] {
			return
		}
		seen[s] = true
		*dst = append(*dst, s)
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aerr := ifc.Addrs()
		if aerr != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsUnspecified() {
				continue
			}
			if ifc.Flags&net.FlagBroadcast != 0 {
				add(&broadcastIfaces, ip4)
			} else {
				add(&otherIfaces, ip4)
			}
		}
	}
	out := append(broadcastIfaces, otherIfaces...)
	_ = sort.SearchStrings
	out = append(out, net.JoinHostPort("127.0.0.1", port))
	return out
}
