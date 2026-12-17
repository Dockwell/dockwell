// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"encoding/base64"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// GrantLife limits offline access to ingest credentials.
const GrantLife = 7 * 24 * time.Hour

// Grant contains only the slice of a plan assigned to this server. It is
// sealed in transit with the session key and on disk with the desired key.
type Grant struct {
	ID         string
	Spec       *r.DrainSpec
	Connection *r.ConnectionSpec
	Legacy     bool
}

// Pack encodes a protobuf for the string map sealed by the delivery key.
func Pack(m proto.Message) (string, error) {
	b, err := proto.Marshal(m)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// Unpack verifies that the sealed map contained a nonempty message.
func Unpack(s string, m proto.Message) error {
	if s == "" {
		return errors.New("the sealed message is missing")
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	defer clear(b)
	return proto.Unmarshal(b, m)
}

// Admits bounds placements. Runtime buffer ownership is enforced by Memory.
func Admits(count int) bool { return count >= 0 && count <= MaxDrains }
