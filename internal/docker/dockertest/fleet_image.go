// SPDX-License-Identifier: AGPL-3.0-only

package dockertest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
)

// pullFleetImage is the fake Engine's OCI pull for the agent's local bridge.
// It checks the manifest and each blob against their SHA-256 digests.
func pullFleetImage(r *http.Request, ref string) (Image, error) {
	host, image, ok := strings.Cut(ref, "/")
	addr, _, err := net.SplitHostPort(host)
	digest := strings.TrimPrefix(image, "dockwell/build@")
	if !ok || err != nil || addr != "127.0.0.1" || !docker.IsImageID(digest) {
		return Image{}, errors.New("unknown image")
	}
	var auth struct{ Username, Password string }
	raw, err := base64.URLEncoding.DecodeString(r.Header.Get("X-Registry-Auth"))
	if err != nil || json.Unmarshal(raw, &auth) != nil || auth.Username != "dockwell" {
		return Image{}, errors.New("no local registry credentials")
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	read := func(path, digest string, size int64, dest io.Writer) error {
		//nolint:gosec // the fake Docker Engine only connects to an authenticated numeric loopback endpoint.
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://"+host+"/v2/dockwell/build/"+path, http.NoBody)
		if err != nil {
			return err
		}
		req.SetBasicAuth(auth.Username, auth.Password)
		resp, err := client.Do(req) //nolint:gosec // redirects are refused and the target is loopback.
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return errors.New("the registry refused an image read")
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(dest, h), io.LimitReader(resp.Body, size+1))
		if err != nil || n > size || "sha256:"+hex.EncodeToString(h.Sum(nil)) != digest {
			return errors.New("image digest mismatch")
		}
		return nil
	}
	type descriptor struct {
		Digest string
		Size   int64
	}
	var manifest struct {
		Config descriptor
		Layers []descriptor
	}
	var body strings.Builder
	if err := read("manifests/"+digest, digest, 1<<20, &body); err != nil || json.Unmarshal([]byte(body.String()), &manifest) != nil {
		return Image{}, errors.New("invalid manifest")
	}
	body.Reset()
	if err := read("blobs/"+manifest.Config.Digest, manifest.Config.Digest, 1<<20, &body); err != nil {
		return Image{}, err
	}
	var config struct {
		Config       docker.Config
		Architecture string
	}
	if err := json.Unmarshal([]byte(body.String()), &config); err != nil {
		return Image{}, err
	}
	var size int64
	for _, b := range manifest.Layers {
		if err := read("blobs/"+b.Digest, b.Digest, b.Size, io.Discard); err != nil {
			return Image{}, err
		}
		size += b.Size
	}
	return Image{Digest: digest, ConfigDigest: manifest.Config.Digest, Architecture: config.Architecture, Config: config.Config, Size: size}, nil
}
