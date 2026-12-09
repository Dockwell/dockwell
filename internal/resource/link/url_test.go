// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"slices"
	"testing"
)

func TestCacheTemplatesIdentifyOnlyHostVariables(t *testing.T) {
	for kind, template := range map[string]string{
		"redis":         "redis://${USER}:${PASSWORD}@${HOST}:${PORT}/${DATABASE}",
		"rediss":        "rediss://${USER}:${PASSWORD}@${HOST}:${PORT}/${DATABASE}",
		"valkey":        "valkey://${USER}:${PASSWORD}@${HOST}:${PORT}/${DATABASE}",
		"address":       "${HOST}:${PORT}",
		"stackexchange": "${HOST}:${PORT},password=${PASSWORD},ssl=False,user=${USER}",
		"parameters":    "user=${USER};password='x host=${PASSWORD}';host=${HOST};port=${PORT};db=${DATABASE}",
	} {
		if got := URLHostNames(template); !slices.Equal(got, []string{"HOST"}) {
			t.Errorf("%s host variables: %v", kind, got)
		}
	}
	list := "redis+sentinel://${USER}:${PASSWORD}@${HOST_A}:${PORT_A},${HOST_B}:${PORT_B}/${GROUP}"
	if got := URLHostNames(list); !slices.Equal(got, []string{"HOST_A", "HOST_B"}) {
		t.Errorf("Sentinel host variables: %v", got)
	}
	if got := URLHostNames("redis://${USER}:${PASSWORD}@named-cache:6379/0?client=${NAME}"); len(got) != 0 {
		t.Errorf("a literal endpoint has no rewritable host: %v", got)
	}
}
