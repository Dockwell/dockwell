// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

// DialsOnlyInternet says whether the public delegation reader refuses, at dial,
// a nameserver at a private address, as a delegation can name one (#1275). It
// asks the reader's own dial check about a private address of each family, so it
// holds for whatever check this build has: a trace starts a reading only when it
// does (ADR 0144). In tests, and under DOCKWELL_TEST=1, the reader reaches this
// machine alone, so it holds there too.
func DialsOnlyInternet() bool {
	for _, addr := range []string{"10.0.0.53:53", "192.168.0.53:53", "[fd00::53]:53"} {
		if checkDialTarget(addr) == nil {
			return false
		}
	}
	return true
}
