// SPDX-License-Identifier: AGPL-3.0-only

package githooks

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAPushMatchesTheRefABuildFollows(t *testing.T) {
	for _, tc := range []struct {
		built, pushed string
		want          bool
	}{
		{"refs/heads/main", "refs/heads/main", true},
		{"refs/heads/main", "refs/heads/main-2", false},
		{"refs/heads/main", "refs/tags/main", false},
		{"main", "refs/heads/main", true},
		{"v1.2", "refs/tags/v1.2", true},
		{"main", "refs/pull/1/head", false},
		{"", "refs/heads/trunk", true},
		{"", "refs/heads/main", false},
	} {
		if got := sameRef(tc.built, tc.pushed, "trunk"); got != tc.want {
			t.Errorf("a build of %q, a push to %q: %t, want %t", tc.built, tc.pushed, got, tc.want)
		}
	}
	if sameRef("", "refs/heads/main", "") {
		t.Error("a push matched a default branch the payload doesn't name")
	}
}

func TestAPushMatchesTheRepositoryABuildFetches(t *testing.T) {
	for _, tc := range []struct {
		built  string
		pushed []string
		want   bool
	}{
		{"https://github.com/acme/web", []string{"https://github.com/acme/web.git"}, true},
		{"https://github.com/acme/web.git", []string{"", "https://github.com/acme/web"}, true},
		{"https://GitHub.com/Acme/Web", []string{"https://github.com/acme/web.git"}, true},
		{"https://git.example.com:443/acme/web", []string{"https://git.example.com/acme/web.git"}, true},
		{"http://192.0.2.10:3000/acme/web.git", []string{"http://192.0.2.10:3000/acme/web.git"}, true},
		{"http://192.0.2.10:3000/acme/web.git", []string{"http://192.0.2.10/acme/web.git"}, false},
		{"https://github.com/acme/web", []string{"https://github.com/acme/web-fork.git"}, false},
		{"https://github.com/acme/web", []string{"https://example.com/acme/web.git"}, false},
		{"https://github.com/acme/web", nil, false},
		{"", []string{""}, false},
	} {
		if got := sameRepository(tc.built, tc.pushed...); got != tc.want {
			t.Errorf("a build from %q, a push to %q: %t, want %t", tc.built, tc.pushed, got, tc.want)
		}
	}
}

func TestADeliveryIDIsShortAndPlain(t *testing.T) {
	for id, want := range map[string]bool{
		"72d3162e-cc78-11e3-81ab-4c9367dc0958": true,
		"":                                     false,
		"a b":                                  false,
		"x\ny":                                 false,
		string(make([]byte, 101)):              false,
	} {
		if got := deliveryID(id); got != want {
			t.Errorf("deliveryID(%q) = %t, want %t", id, got, want)
		}
	}
}

// Each provider's push reads as the refs it moved, the refs it deleted, and the
// repository's URLs.
func TestEachProvidersPushReadsTheSame(t *testing.T) {
	for _, tc := range []struct {
		what          string
		read          func([]byte) (pushed, error)
		body          string
		refs, gone    []string
		repos         []string
		defaultBranch string
	}{
		{
			"GitHub's", readGitHub,
			`{"ref":"refs/heads/main","after":"9fceb02d0ae598e95dc970b74767f19372d61af8","repository":{"clone_url":"https://github.com/acme/web.git","html_url":"https://github.com/acme/web","default_branch":"main"}}`,
			[]string{"refs/heads/main"},
			nil,
			[]string{"https://github.com/acme/web.git", "https://github.com/acme/web"},
			"main",
		},
		{
			"GitHub's deleting a branch", readGitHub,
			`{"ref":"refs/heads/old","after":"0000000000000000000000000000000000000000","deleted":true,"repository":{}}`,
			nil,
			[]string{"refs/heads/old"},
			[]string{"", ""},
			"",
		},
		{
			"Plain SSH", readGitHub,
			`{"ref":"refs/heads/main","after":"9fceb02d0ae598e95dc970b74767f19372d61af8","repository":{"ssh_url":"git@git.example.com:/srv/git/web.git","default_branch":"main"}}`,
			[]string{"refs/heads/main"},
			nil,
			[]string{"", "", "git@git.example.com:/srv/git/web.git"},
			"main",
		},
		{
			"GitLab's", readGitLab,
			`{"object_kind":"push","ref":"refs/heads/main","after":"9fceb02d0ae598e95dc970b74767f19372d61af8","project":{"git_http_url":"https://gitlab.example.com/acme/web.git","web_url":"https://gitlab.example.com/acme/web","default_branch":"main"}}`,
			[]string{"refs/heads/main"},
			nil,
			[]string{"https://gitlab.example.com/acme/web.git", "https://gitlab.example.com/acme/web"},
			"main",
		},
		{
			"GitLab's of a tag", readGitLab,
			`{"object_kind":"tag_push","ref":"refs/tags/v1.2","after":"9fceb02d0ae598e95dc970b74767f19372d61af8","project":{"web_url":"https://gitlab.example.com/acme/web"}}`,
			[]string{"refs/tags/v1.2"},
			nil,
			[]string{"", "https://gitlab.example.com/acme/web"},
			"",
		},
		{
			"GitLab's deleting a branch", readGitLab,
			`{"object_kind":"push","ref":"refs/heads/old","after":"0000000000000000000000000000000000000000","project":{}}`,
			nil,
			[]string{"refs/heads/old"},
			[]string{"", ""},
			"",
		},
		{
			"Bitbucket's, of two branches, a tag, and one deleted", readBitbucket,
			`{"push":{"changes":[
				{"new":{"type":"branch","name":"dev","target":{"hash":"9fceb02d"}},"old":{"type":"branch","name":"dev"}},
				{"new":{"type":"branch","name":"main"},"old":null,"created":true},
				{"new":{"type":"annotated_tag","name":"v1.2"}},
				{"new":null,"old":{"type":"branch","name":"old"},"closed":true}
			]},"repository":{"full_name":"acme/web","links":{"html":{"href":"https://bitbucket.org/acme/web"}}}}`,
			[]string{"refs/heads/dev", "refs/heads/main", "refs/tags/v1.2"},
			[]string{"refs/heads/old"},
			[]string{"https://bitbucket.org/acme/web"},
			"",
		},
	} {
		got, err := tc.read([]byte(tc.body))
		if err != nil {
			t.Errorf("%s: %v", tc.what, err)
			continue
		}
		if !slices.Equal(got.refs, tc.refs) || !slices.Equal(got.gone, tc.gone) || !slices.Equal(got.repos, tc.repos) || got.defaultBranch != tc.defaultBranch {
			t.Errorf("%s read as %+v", tc.what, got)
		}
	}
	for _, read := range []func([]byte) (pushed, error){readGitHub, readGitLab, readBitbucket} {
		if _, err := read([]byte(`not JSON`)); err == nil {
			t.Error("a payload that isn't JSON read as a push")
		}
	}
}

// A push whose ref is longer than Git's are isn't read, as it's kept and said
// back; and a reason starts with a capital whatever its first letter.
func TestAPushIsReadWithinItsLimits(t *testing.T) {
	long := pushed{refs: []string{"refs/heads/" + strings.Repeat("a", maxRef)}}
	if long.fits() {
		t.Error("a ref past the limit fits")
	}
	if fine := (pushed{refs: []string{"refs/heads/main"}, gone: []string{"refs/heads/old"}}); !fine.fits() {
		t.Error("a short ref doesn't fit")
	}
	if got := capital("über alles"); got != "Über alles" {
		t.Errorf("capital = %q", got)
	}
}

// A source is an IPv4 address, or an IPv6 /48, as one sender holds many of its
// addresses; and a body has time as its length says it needs, 2 s at least.
func TestASourceAndItsTimeToSend(t *testing.T) {
	for addr, want := range map[string]string{
		"203.0.113.9:443":            "203.0.113.9",
		"[::ffff:203.0.113.9]:443":   "203.0.113.9",
		"[2001:db8:1:2::1]:443":      "2001:db8:1::/48",
		"[2001:db8:1:ffff::abcd]:80": "2001:db8:1::/48",
		"[2001:db8:2::1]:443":        "2001:db8:2::/48",
		"not an address":             "not an address",
	} {
		if got := sourceBlock(addr); got != want {
			t.Errorf("sourceBlock(%q) = %q, want %q", addr, got, want)
		}
	}
	for _, c := range []struct {
		length int64
		want   time.Duration
	}{
		{-1, ReadFor},
		{0, 2 * time.Second},
		{1000, 2 * time.Second},
		{512 << 10, 8 * time.Second},
		{MaxBody, ReadFor},
	} {
		if got := readDeadline(c.length, ReadFor); got != c.want {
			t.Errorf("a body of %d bytes has %v, want %v", c.length, got, c.want)
		}
	}
}

// What a payload names is kept only so far, cut where a letter starts.
func TestClipKeepsSoMuch(t *testing.T) {
	for _, c := range []struct {
		s    string
		n    int
		want string
	}{
		{"github.com/acme/web", 256, "github.com/acme/web"},
		{"abcdef", 3, "abc…"},
		{"ab€cd", 3, "ab…"},
		{"ab€cd", 5, "ab€…"},
	} {
		if got := clip(c.s, c.n); got != c.want {
			t.Errorf("clip(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
		}
	}
}

// A delivery to the App's webhook is checked against two secrets each time, the
// decoy in place of what isn't there: a webhook there isn't, one with its secret
// alone, and one in a new secret's overlap take the same work.
func TestEveryAppDeliveryIsCheckedAgainstTwoSecrets(t *testing.T) {
	t.Parallel()
	for _, secrets := range [][][]byte{{decoySecret}, {[]byte("one")}, {[]byte("one"), []byte("two")}} {
		if got := padded(secrets); len(got) != 2 {
			t.Errorf("%d secrets padded to %d", len(secrets), len(got))
		}
	}
}
