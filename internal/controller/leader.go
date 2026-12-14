package controller

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"
)

// Election of the leader controller replica — shared by the alert and the
// connection manager. There is no shared storage, and the controller does not
// call the Kubernetes API for this: the replicas find each other through the
// DNS of a headless Service (replicas.dns, otherwise alert.peers.dns); the
// leader is the replica with the lowest address among those answering
// /healthz. A DNS error — this replica is the leader (a duplicate is safer
// than silence: all of the leader's actions are idempotent).

// leadership — the result of the election.
type leadership struct {
	leader bool
	// single — the only replica (replicas.dns and alert.peers.dns are not set).
	single bool
	// other — the replica with a lower address that answers (when leader=false).
	other netip.Addr
	// dnsErr — the replicas were not found (DNS error); leader=true.
	dnsErr string
}

// leader elects the leader replica (polls /healthz of the replicas with a
// lower address).
func (c *Controller) leader(ctx context.Context) leadership {
	rs := c.cfg.Load().replicas()
	if rs.DNS == "" {
		return leadership{leader: true, single: true}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := c.opt.Resolver.LookupHost(ctx, rs.DNS)
	if err != nil {
		return leadership{leader: true, dnsErr: err.Error()}
	}
	self := c.selfIPs()
	var mine netip.Addr
	var peers []netip.Addr
	for _, s := range ips {
		ip, err := netip.ParseAddr(s)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if slices.Contains(self, ip) {
			if !mine.IsValid() || ip.Less(mine) {
				mine = ip
			}
			continue
		}
		peers = append(peers, ip)
	}
	slices.SortFunc(peers, netip.Addr.Compare)
	for _, p := range peers {
		if mine.IsValid() && !p.Less(mine) {
			break
		}
		if c.replicaAlive(ctx, p, rs.Port) {
			return leadership{other: p}
		}
	}
	return leadership{leader: true}
}

func (c *Controller) replicaAlive(ctx context.Context, ip netip.Addr, port int) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip.String(), strconv.Itoa(port))+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := c.opt.Client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	if uid, own := resp.Header.Get(HeaderObjectUID), c.cfg.Load().ObjectUID; uid != "" && own != "" && uid != own {
		// A controller of another object of the same name (the previous
		// one, still terminating behind the same headless Service): not a
		// replica of this one. One that does not say (older than
		// 1.9.0-rc.5) is taken for one, as before.
		return false
	}
	return resp.StatusCode == http.StatusOK
}

// HeaderObjectUID is the header of the controller's /healthz answer that
// carries the UID of the Egress object it serves (object_uid).
const HeaderObjectUID = "X-Watari-Object-Uid"
