// SPDX-License-Identifier: AGPL-3.0-only

// Package link is the "link" kind: how one of an app's needs is met, such as its
// database, by what meets it and the variables and secrets it sets in the app's
// environment, which the app's services use by name. It has revisions and plans
// like any kind, and runs on no server: the control plane holds it, as it holds a
// variable. See
// docs/adr/0084-what-an-app-needs-met-by-a-new-service-one-you-run-or-a-connection.md.
package link

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/backup/s3"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/connection"
)

// Kind is the link kind.
const Kind resource.Kind = "link"

// Type is the kind.
type Type struct{}

var (
	_ resource.Type     = Type{}
	_ resource.Unplaced = Type{}
	_ resource.Referrer = Type{}
	_ resource.Tied     = Type{}
)

// Kind returns "link".
func (Type) Kind() resource.Kind { return Kind }

// Level is the environment, as the app's.
func (Type) Level() resource.Level { return resource.LevelEnvironment }

// IDPrefix is "lnk".
func (Type) IDPrefix() string { return "lnk" }

// New returns an empty Link.
func (Type) New() proto.Message { return &resourcev1.Link{} }

// Unplaced says the control plane holds it.
func (Type) Unplaced() {}

// CheckName takes a need's name, as a service's.
func (Type) CheckName(name string) error {
	return resource.CheckLabel("link", name, "db")
}

var (
	// envName is what a Compose file can call a variable.
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// databaseName is what every engine takes as it is, unquoted (ADR 0038).
	databaseName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// Validate refuses a link that can't say what it sets.
func (Type) Validate(spec proto.Message) error {
	l := spec.(*resourcev1.Link)
	if l.GetKind() != resourcev1.LinkKind_LINK_KIND_CUSTOM {
		usesCustom := l.GetCustomApp() != "" || slices.ContainsFunc(l.GetSets(), func(s *resourcev1.LinkSet) bool {
			return CustomSource(s) != "" || CustomDestination(s) != "" || s.GetCustomSecret() || s.GetCustomFileEnv() != "" || s.GetCustomUrlParts()
		})
		if usesCustom {
			return errors.New("only a Custom link holds Custom field mappings")
		}
	}
	if l.GetConnection() != "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED {
		return validateToConnection(l)
	}
	switch {
	case strings.TrimSpace(l.GetLabel()) == "" || strings.ContainsAny(l.GetLabel(), "\r\n"):
		return errors.New("a link needs a label on one line, such as Database")
	case l.GetPrefix() != "" || len(l.GetFeatures()) > 0:
		return errors.New("a link to a database takes no prefix or features, which a link to storage does")
	case l.GetSender() != "" || l.GetSenderName() != "":
		return errors.New("a link to a database takes no sender, which a link to a mail server does")
	case l.GetService() == "":
		return errors.New("a link needs the service that meets it, by name")
	case l.GetMeetsEnvironment() != "" && !strings.HasPrefix(l.GetMeetsEnvironment(), "env_"):
		return errors.New("a link names the environment of what meets it by its ID, such as env_…")
	case resourcev1.LinkEngine_name[int32(l.GetEngine())] == "" || l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_UNSPECIFIED:
		return errors.New("a link needs the engine of what meets it")
	case len(l.GetAccepts()) == 0:
		return errors.New("a link needs the engines its app takes")
	case len(l.GetSets()) == 0:
		return errors.New("a link needs the names it sets, such as DB_HOST")
	}
	for _, a := range l.GetAccepts() {
		if a.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_UNSPECIFIED {
			return errors.New("each engine a link's app takes needs naming")
		}
		if err := CheckVersions(a.GetVersions()); err != nil {
			return err
		}
	}
	for field, name := range map[string]string{"database": l.GetDatabaseName(), "user": l.GetUser()} {
		if name != "" && !databaseName.MatchString(name) {
			return fmt.Errorf("a link's %s %q needs lowercase letters, digits and underscores, starting with a letter, at most 32", field, name)
		}
	}
	seen := map[string]bool{}
	for _, s := range l.GetSets() {
		switch {
		case !envName.MatchString(s.GetName()):
			return fmt.Errorf("%q isn't a name a service can read, such as DB_HOST", s.GetName())
		case seen[s.GetName()]:
			return fmt.Errorf("a link sets %s twice", s.GetName())
		case s.GetPart() == resourcev1.LinkPart_LINK_PART_UNSPECIFIED || resourcev1.LinkPart_name[int32(s.GetPart())] == "":
			return fmt.Errorf("a link sets %s, and needs to say what it holds", s.GetName())
		case s.GetTemplate() != "" && s.GetPart() != resourcev1.LinkPart_LINK_PART_URL:
			return fmt.Errorf("a link writes %s from a template, which only a URL takes", s.GetName())
		}
		seen[s.GetName()] = true
	}
	return nil
}

// connectionParts are the parts a link to a connection sets, beside PART_MET,
// PART_PATH_STYLE and PART_KEY_PREFIX, which it writes in the app's own words.
var connectionParts = map[resourcev1.LinkPart]bool{
	resourcev1.LinkPart_LINK_PART_ENDPOINT: true, resourcev1.LinkPart_LINK_PART_REGION: true, resourcev1.LinkPart_LINK_PART_BUCKET: true,
	resourcev1.LinkPart_LINK_PART_ACCESS_KEY_ID: true, resourcev1.LinkPart_LINK_PART_SECRET_KEY: true, resourcev1.LinkPart_LINK_PART_PUBLIC_URL: true,
	resourcev1.LinkPart_LINK_PART_PATH_STYLE: true, resourcev1.LinkPart_LINK_PART_MET: true, resourcev1.LinkPart_LINK_PART_KEY_PREFIX: true,
}

// smtpParts are the parts a link to a mail server sets, beside PART_MET and
// PART_SECURITY, which it writes in the app's own words.
var smtpParts = map[resourcev1.LinkPart]bool{
	resourcev1.LinkPart_LINK_PART_HOST: true, resourcev1.LinkPart_LINK_PART_PORT: true, resourcev1.LinkPart_LINK_PART_USER: true,
	resourcev1.LinkPart_LINK_PART_PASSWORD: true, resourcev1.LinkPart_LINK_PART_URL: true, resourcev1.LinkPart_LINK_PART_SENDER: true,
	resourcev1.LinkPart_LINK_PART_SENDER_NAME: true, resourcev1.LinkPart_LINK_PART_SECURITY: true, resourcev1.LinkPart_LINK_PART_MET: true,
}

// ReadThrough marks a link as what a value of its prefix reads (ADR 0099): a change
// to it takes in what reads it.
func (Type) ReadThrough() {}

// ChangesWhatsRead says whether a change reaches the values that read the link: what
// they read of it is a link to a connection's prefix, or the sender a link to a mail
// server says for its app. A database's link is read through the database, as before.
func (Type) ChangesWhatsRead(current, spec proto.Message) bool {
	was, ok := current.(*resourcev1.Link)
	is, same := spec.(*resourcev1.Link)
	return !ok || !same || was.GetPrefix() != is.GetPrefix() || was.GetSender() != is.GetSender() || was.GetSenderName() != is.GetSenderName()
}

// KeepsToPrefix says whether a link's app keeps its files under the link's prefix: it
// sets the name that tells the app the prefix (PART_KEY_PREFIX). An app told none
// writes where it likes, which Dockwell takes as the bucket's root, whatever prefix
// the link names (ADR 0099).
func KeepsToPrefix(l *resourcev1.Link) bool {
	return slices.ContainsFunc(l.GetSets(), func(s *resourcev1.LinkSet) bool { return s.GetPart() == resourcev1.LinkPart_LINK_PART_KEY_PREFIX })
}

// Kept is where a link's app keeps its files in the bucket: the link's prefix where
// the app keeps to it, and otherwise the bucket's root, "".
func Kept(l *resourcev1.Link) string {
	if KeepsToPrefix(l) {
		return l.GetPrefix()
	}
	return ""
}

// CheckPrefix refuses a prefix that isn't folders in a bucket, for the link and for
// what checks a connection before a link is planned, so a check never writes
// outside where the link will.
func CheckPrefix(prefix string) error {
	if s3.CheckPrefix(prefix) != nil {
		return fmt.Errorf("%q isn't a prefix in a bucket. Write it as folders, each ending with a slash, such as outline/", prefix)
	}
	return nil
}

// validateToConnection refuses a link to a connection that says what only a link to
// a database does, or sets what a connection doesn't hold (ADR 0099).
func validateToConnection(l *resourcev1.Link) error {
	switch {
	case strings.TrimSpace(l.GetLabel()) == "" || strings.ContainsAny(l.GetLabel(), "\r\n"):
		return errors.New("a link needs a label on one line, such as Storage")
	case l.GetConnection() == "":
		return errors.New("a link to storage or a mail server names the connection that meets it")
	case l.GetKind() == resourcev1.LinkKind_LINK_KIND_SMTP:
		return validateToMail(l)
	case l.GetKind() == resourcev1.LinkKind_LINK_KIND_CUSTOM:
		return validateToCustom(l)
	case l.GetKind() != resourcev1.LinkKind_LINK_KIND_S3:
		return errors.New("a link to a connection reaches S3 storage or a mail server. Set its kind to LINK_KIND_S3 or LINK_KIND_SMTP")
	case l.GetSender() != "" || l.GetSenderName() != "":
		return errors.New("a link to storage takes no sender, which a link to a mail server does")
	case l.GetService() != "" || l.GetMeetsEnvironment() != "" || l.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_UNSPECIFIED ||
		len(l.GetAccepts()) > 0 || l.GetDatabaseName() != "" || l.GetUser() != "" || l.GetSetOnce():
		return errors.New("a link to a connection names no service, environment, engine, database or user, which only a link to a database does")
	case len(l.GetSets()) == 0:
		return errors.New("a link needs the names it sets, such as S3_BUCKET")
	case CheckPrefix(l.GetPrefix()) != nil:
		return CheckPrefix(l.GetPrefix())
	}
	for _, f := range l.GetFeatures() {
		if f == resourcev1.LinkFeature_LINK_FEATURE_UNSPECIFIED || resourcev1.LinkFeature_name[int32(f)] == "" {
			return errors.New("each feature a link's app needs needs naming")
		}
	}
	seen := map[string]bool{}
	for _, s := range l.GetSets() {
		switch {
		case !envName.MatchString(s.GetName()):
			return fmt.Errorf("%q isn't a name a service can read, such as S3_BUCKET", s.GetName())
		case seen[s.GetName()]:
			return fmt.Errorf("a link sets %s twice", s.GetName())
		case !connectionParts[s.GetPart()]:
			return fmt.Errorf("a link to storage sets %s as %s, which storage doesn't have", s.GetName(), s.GetPart())
		case s.GetTemplate() != "" || s.GetTlsOn() != "" || s.GetTlsOff() != "":
			return fmt.Errorf("a link to storage writes %s as the connection holds it, with no template or TLS words", s.GetName())
		}
		seen[s.GetName()] = true
	}
	return nil
}

// References names the service that meets it, in this environment, so it can't go
// while the link reads it. One in another environment is the link's to check as it's
// planned (ADR 0084).
func (Type) References(spec proto.Message) []resource.Reference {
	l := spec.(*resourcev1.Link)
	if l.GetMeetsEnvironment() != "" || l.GetConnection() != "" {
		// A connection is the organization's, which its values pin (ADR 0099).
		return nil
	}
	return []resource.Reference{{Kind: "service", Name: l.GetService(), Verb: "read", Apart: true}}
}

// Ties are the values a link sets, a secret for each that holds the password, so a
// change that deletes its app or its database takes it, with them, once nothing left
// reads them (ADR 0084).
//
// A link to a server another environment runs stands for the network it reaches it
// on too, named for it (<need>-link), which goes with it.
func (Type) Ties(name string, spec proto.Message) []resource.Ref {
	l := spec.(*resourcev1.Link)
	var out []resource.Ref
	if l.GetMeetsEnvironment() != "" {
		out = append(out, resource.Ref{Kind: "network", Name: name + "-link"})
	}
	for _, s := range l.GetSets() {
		kind := resource.Kind("variable")
		if SecretIn(l, s) {
			kind = "secret"
		}
		out = append(out, resource.Ref{Kind: kind, Name: s.GetName()})
	}
	return out
}

// ReferenceKinds is services.
func (Type) ReferenceKinds() []resource.Kind { return []resource.Kind{"service"} }

// Secret reports a part that holds the password, or a connection's key, and so is
// kept as a secret.
func Secret(s *resourcev1.LinkSet) bool {
	switch s.GetPart() {
	case resourcev1.LinkPart_LINK_PART_PASSWORD, resourcev1.LinkPart_LINK_PART_ACCESS_KEY_ID, resourcev1.LinkPart_LINK_PART_SECRET_KEY:
		return true
	case resourcev1.LinkPart_LINK_PART_URL:
		return s.GetTemplate() == "" || strings.Contains(s.GetTemplate(), "{password}")
	default:
		return false
	}
}

// SecretIn is Secret for a set of the link l: a mail server's user is one of its
// keys too, as a provider's key ID often is, so it goes only as a secret.
func SecretIn(l *resourcev1.Link, s *resourcev1.LinkSet) bool {
	return s.GetCustomSecret() || Secret(s) || l.GetKind() == resourcev1.LinkKind_LINK_KIND_SMTP && s.GetPart() == resourcev1.LinkPart_LINK_PART_USER
}

// validateToMail refuses a link to a mail server that says what only a link to a
// database or to storage does, sets what a mail server doesn't have, or names a
// sender that isn't an address alone (ADR 0099).
func validateToMail(l *resourcev1.Link) error {
	switch {
	case l.GetService() != "" || l.GetMeetsEnvironment() != "" || l.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_UNSPECIFIED ||
		len(l.GetAccepts()) > 0 || l.GetDatabaseName() != "" || l.GetUser() != "" || l.GetSetOnce():
		return errors.New("a link to a connection names no service, environment, engine, database or user, which only a link to a database does")
	case l.GetPrefix() != "" || len(l.GetFeatures()) > 0:
		return errors.New("a link to a mail server takes no prefix or features, which a link to storage does")
	case len(l.GetSets()) == 0:
		return errors.New("a link needs the names it sets, such as SMTP_HOST")
	}
	if err := connection.CheckSender(l.GetSender()); err != nil {
		return err
	}
	if err := connection.CheckSenderName(l.GetSenderName()); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, s := range l.GetSets() {
		switch {
		case !envName.MatchString(s.GetName()):
			return fmt.Errorf("%q isn't a name a service can read, such as SMTP_HOST", s.GetName())
		case seen[s.GetName()]:
			return fmt.Errorf("a link sets %s twice", s.GetName())
		case !smtpParts[s.GetPart()]:
			return fmt.Errorf("a link to a mail server sets %s as %s, which a mail server doesn't have", s.GetName(), s.GetPart())
		case s.GetTemplate() != "" || s.GetTlsOn() != "" || s.GetTlsOff() != "":
			return fmt.Errorf("a link to a mail server writes %s as the connection holds it, with no template or TLS words", s.GetName())
		}
		seen[s.GetName()] = true
	}
	return nil
}

// A comparator is one test of a version: an operator, and the dotted numbers it
// compares with, at their own precision.
var comparator = regexp.MustCompile(`^(>=|<=|>|<|=)?(\d+(?:\.\d+)*)$`)

// CheckVersions refuses versions that aren't comparators on dotted numbers,
// separated by spaces, such as ">=10.6 <12". Empty takes any.
func CheckVersions(versions string) error {
	for _, c := range strings.Fields(versions) {
		if !comparator.MatchString(c) {
			return fmt.Errorf("%q isn't a version to compare with. Write one as >=8.0, <12 or =16, separated by spaces", c)
		}
	}
	return nil
}

// Takes reports whether a version is within versions: each comparator holds of the
// version cut to the comparator's own precision, so <=8.4 takes 8.4.11, and >=10.6
// takes 10.6.21. A version is read as its leading dotted numbers, so 11.4.4-MariaDB
// is 11.4.4. One with no number in front, such as latest, is taken by no range but
// the empty one. Empty takes any.
func Takes(versions, version string) bool {
	cs := strings.Fields(versions)
	if len(cs) == 0 {
		return true
	}
	have := Numbers(version)
	if len(have) == 0 {
		return false
	}
	for _, c := range cs {
		m := comparator.FindStringSubmatch(c)
		if m == nil {
			return false
		}
		want := Numbers(m[2])
		got := make([]int, len(want))
		copy(got, have)
		cmp := compare(got, want)
		ok := false
		switch m[1] {
		case ">=":
			ok = cmp >= 0
		case "<=":
			ok = cmp <= 0
		case ">":
			ok = cmp > 0
		case "<":
			ok = cmp < 0
		default:
			ok = cmp == 0
		}
		if !ok {
			return false
		}
	}
	return true
}

// Numbers are a version's leading dotted numbers: 11.4.4 for "11.4.4-MariaDB".
func Numbers(version string) []int {
	var out []int
	for part := range strings.SplitSeq(version, ".") {
		digits := part
		if i := strings.IndexFunc(part, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
			digits = part[:i]
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			break
		}
		out = append(out, n)
		if digits != part {
			break
		}
	}
	return out
}

func compare(a, b []int) int {
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}

// PrefixesMeet says two prefixes in one bucket overlap: they're the same, or one
// holds the other, as "" holds every prefix and "site/" holds "site/media/". Two
// links to one connection whose prefixes meet would have their apps overwrite and
// delete each other's files.
func PrefixesMeet(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// FreePrefix is want, such as "ghost/", if it meets none of taken, and otherwise the
// first of "ghost-2/", "ghost-3/" and on that meets none. A want of "" (the bucket's
// root) has no other to offer, nor does any want where a link keeps to the root
// already, so it stays as it is, for the engine to refuse. Each candidate is one
// folder whose name no taken prefix has, so the search ends.
func FreePrefix(want string, taken []string) string {
	free := func(p string) bool {
		return !slices.ContainsFunc(taken, func(t string) bool { return PrefixesMeet(p, t) })
	}
	if free(want) || want == "" || slices.Contains(taken, "") {
		return want
	}
	// Within a prefix that's taken, no sibling is free either, so it starts again
	// from want's first folder: "ghost/media/" under "ghost/" becomes "ghost-2/".
	stem := strings.TrimSuffix(want, "/")
	if slices.ContainsFunc(taken, func(t string) bool { return strings.HasPrefix(want, t) }) {
		stem, _, _ = strings.Cut(want, "/")
	}
	for i := 2; ; i++ {
		if p := fmt.Sprintf("%s-%d/", stem, i); free(p) {
			return p
		}
	}
}
