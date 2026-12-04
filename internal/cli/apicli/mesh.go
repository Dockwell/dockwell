// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/mesh"
)

func serverMeshView(w io.Writer, status *v1.GetServerMeshResponse) {
	if status.GetMtu() > 0 {
		fmt.Fprintf(w, "Private network · MTU %d\n", status.GetMtu())
	} else if len(status.GetServers()) > 0 {
		fmt.Fprintln(w, "Private network")
	}
	for _, server := range status.GetServers() {
		label := map[string]string{
			"running": "Running", "waiting_agent": "Waiting for agent", "checking_paths": "Checking paths",
			"starting": "Starting WireGuard", "needs_attention": "Needs attention", "not_joined": "Not in the network yet",
		}[server.GetState()]
		if server.GetState() == "no_path" {
			label = "No path to " + server.GetBlockedPeer()
		} else if label == "" {
			label = "Not in the network yet"
		}
		fmt.Fprintf(w, "\n%s · %s\n", server.GetName(), label)
		for _, value := range []string{server.GetAddress(), server.GetContainerBlock(), server.GetEndpoint(), server.GetProblem()} {
			if value != "" {
				fmt.Fprintln(w, "  "+value)
			}
		}
		if guard := server.GetFirewallGuard(); guard != "" {
			fmt.Fprintln(w, "  Firewall guard · "+guard)
		}
		for _, peer := range server.GetPeers() {
			fmt.Fprint(w, "  "+peer.GetName())
			if path := peer.GetPath(); path != "" {
				fmt.Fprint(w, " · "+meshPathName(path))
			}
			if peer.GetRelayServer() != "" {
				fmt.Fprint(w, " via "+peer.GetRelayServer())
			}
			if path := peer.GetPlannedPath(); path != "" {
				fmt.Fprint(w, " · Proposed path "+meshPathName(path))
			}
			if peer.GetRunning() {
				fmt.Fprint(w, " · Running")
			}
			if peer.GetLastHandshake() != nil {
				fmt.Fprintf(w, " · %d bytes received · %d bytes sent", peer.GetReceivedBytes(), peer.GetSentBytes())
			}
			fmt.Fprintln(w)
			if mtu := peer.GetPathMtu(); mtu != 0 {
				fmt.Fprintf(w, "    Path MTU %d\n", mtu)
			}
			if kinds := peer.GetFallbackPaths(); len(kinds) != 0 {
				paths := make([]string, len(kinds))
				for i, kind := range kinds {
					paths[i] = meshPathName(kind)
				}
				fmt.Fprintln(w, "    Measured alternatives · "+strings.Join(paths, " · "))
			}
			if next := peer.GetPathSwitch(); next != nil {
				fmt.Fprintf(w, "    Review a switch to %s. Working paths change only after review.\n", meshPathName(next.GetKind()))
			}
			if switched := peer.GetSwitchedAt(); switched != nil {
				previous, active := meshPathName(peer.GetPreviousPath()), meshPathName(peer.GetPath())
				when := switched.AsTime().Format(time.RFC3339)
				if line := meshSwitchText(peer, active, when); line != "" {
					fmt.Fprintln(w, "    "+line)
				} else if peer.GetSwitchReason() == mesh.PathFailed {
					fmt.Fprintf(w, "    Using %s. %s was down at %s.\n", active, previous, when)
				}
			}
			if peer.GetObservedEndpoint() != "" {
				fmt.Fprintln(w, "    Observed endpoint "+peer.GetObservedEndpoint())
			}
			if peer.GetProblem() != "" {
				fmt.Fprintln(w, "    "+peer.GetProblem())
			}
			for _, test := range peer.GetTests() {
				outcome := map[string]string{
					mesh.ProbePassed: "Answered", mesh.ProbeNoAddress: "No address", mesh.ProbeNoAnswer: "No answer",
					mesh.ProbeNoRoute: "No route", mesh.ProbeRefused: "Refused", "review_required": "Endpoint review required",
				}[test.GetOutcome()]
				if outcome == "" {
					outcome = "Not checked yet"
				}
				fmt.Fprintf(w, "    %s → %s · %s", test.GetFromServer(), test.GetToServer(), meshPathName(test.GetKind()))
				if test.GetEndpoint() != "" {
					fmt.Fprint(w, " · "+test.GetEndpoint())
				}
				fmt.Fprint(w, " · "+outcome)
				if test.GetRttMicros() > 0 {
					fmt.Fprintf(w, " in %.1f ms", float64(test.GetRttMicros())/1000)
				}
				if source := test.GetObservedSource(); source != "" {
					fmt.Fprint(w, " · Source "+source)
				}
				fmt.Fprintln(w)
			}
		}
		if action := server.GetAction(); action != nil {
			if id := action.GetChangeId(); id != "" {
				fmt.Fprintf(w, "  Review plan with dockwell changes get %s\n", id)
			} else {
				fmt.Fprintln(w, "  Review options with dockwell servers plan-mesh")
			}
		}
	}
	for _, link := range status.GetLinks() {
		fmt.Fprintf(w, "\nExplicit link %s ↔ %s\n", link.GetFromSubnet(), link.GetToSubnet())
	}
	for _, retirement := range status.GetRetirements() {
		fmt.Fprintf(w, "\nAddresses held for %s. Waiting for %v\n", retirement.GetServer(), retirement.GetWaitingServers())
	}
}

func meshPathName(kind string) string {
	switch kind {
	case mesh.PathIPv4:
		return "Public IPv4"
	case mesh.PathIPv6:
		return "Public IPv6"
	case mesh.PathTailscale:
		return "Tailscale"
	case mesh.PathRelay:
		return "Dockwell relay"
	default:
		return "Previously reviewed"
	}
}

func meshSwitchText(peer *v1.ServerMeshPeer, active, when string) string {
	chinese := false
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		locale := strings.ReplaceAll(strings.ToLower(os.Getenv(name)), "_", "-")
		if locale == "" {
			continue
		}
		language, _, _ := strings.Cut(locale, ".")
		chinese = language == "zh-cn"
		break
	}
	if chinese {
		switch peer.GetPath() {
		case mesh.PathIPv4:
			active = "公网 IPv4"
		case mesh.PathIPv6:
			active = "公网 IPv6"
		case mesh.PathRelay:
			active = "Dockwell 中继"
		}
	}
	switch peer.GetSwitchState() {
	case "restored":
		if chinese {
			return "已于 " + when + " 恢复 " + active + "。"
		}
		return "Restored " + active + " at " + when + "."
	case "confirmed":
		if chinese {
			return "已于 " + when + " 切换到 " + active + "，并通过了完整包大小的检查。"
		}
		return "Confirmed " + active + " at full packet size after switching at " + when + "."
	}
	if peer.GetSwitchReason() == mesh.PathRelayMoved {
		if chinese {
			return "已于 " + when + " 切换到已审核的中继地址。"
		}
		return "Switched to the reviewed relay address at " + when + "."
	}
	if peer.GetSwitchState() == "reviewed" || peer.GetSwitchReason() == mesh.PathRecovered {
		if chinese {
			return "已于 " + when + " 切换到已审核的 " + active + " 路径。"
		}
		return "Switched to the reviewed " + active + " path at " + when + "."
	}
	return ""
}
