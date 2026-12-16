// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// SetPreviewSanitizedSeed is deliberately opt-in, including on local agents.
func (e *Engine) SetPreviewSanitizedSeed(fn func(string) bool) { e.previewSanitizedSeed = fn }

func previewRootSecret(env, name string) string {
	return fmt.Sprintf("DOCKWELL_DB_%X", sha256.Sum256([]byte(env+"/"+name)))
}

func previewSQLDatabase(name string) bool {
	return name == "PostgreSQL" || name == "MySQL" || name == "MariaDB"
}

// Database passwords are never eligible for shared-values, even when an
// application also references the same secret or variable under another name.
func previewPasswordRefs(src *loadedSource) (map[string]bool, map[string]bool) {
	secrets, vars := map[string]bool{}, map[string]bool{}
	for _, entry := range src.services {
		svc := entry.spec
		found, ok := database.FromSpec(svc)
		if !ok {
			continue
		}
		for _, key := range slices.Concat(found.Engine.Password, []string{"MYSQL_PASSWORD", "MARIADB_PASSWORD"}) {
			for _, k := range []string{key, key + "_FILE"} {
				if name, ok := svc.GetSecrets()[k]; ok {
					secrets[cmp.Or(name, k)] = true
				}
				if name, ok := svc.GetVariables()[k]; ok {
					vars[cmp.Or(name, k)] = true
				}
			}
		}
	}
	for _, u := range src.dbUsers {
		secrets[u.spec.GetPassword()] = true
	}
	return secrets, vars
}

// Database users local to this environment, with a freshly generated
// password on the corresponding preview link.
type previewLogin struct{ user, db, secret string }

func previewLogins(src *loadedSource, svc *resourcev1.Service, env, serviceName string) []previewLogin {
	var out []previewLogin
	for _, l := range src.links {
		link := l.spec
		if link.GetService() != serviceName || link.GetConnection() != "" || cmp.Or(link.GetMeetsEnvironment(), env) != env {
			continue
		}
		for _, set := range link.GetSets() {
			if set.GetPart() != resourcev1.LinkPart_LINK_PART_PASSWORD || set.GetName() == "" {
				continue
			}
			login := previewLogin{link.GetUser(), link.GetDatabaseName(), set.GetName()}
			for _, u := range src.dbUsers {
				if u.spec.GetService() == serviceName && u.spec.GetPassword() == login.secret {
					login.user, login.db = u.rec.Name, database.Owned(u.rec.Name, u.spec)
					break
				}
			}
			if login.user == "" {
				login.user = previewConfiguredUser(src, svc)
			}
			if login.user != "" && !slices.Contains(out, login) {
				out = append(out, login)
			}
		}
	}
	return out
}

func previewSetting(src *loadedSource, svc *resourcev1.Service, key string) string {
	if ref, ok := svc.GetVariables()[key]; ok {
		return src.variables[cmp.Or(ref, key)].spec.GetValue()
	}
	return svc.GetApp().GetEnv()[key]
}

// The MySQL images create a second, non-root user from their USER setting.
func previewConfiguredUser(src *loadedSource, svc *resourcev1.Service) string {
	switch database.Repository(svc.GetApp().GetImage()) {
	case "postgres":
		return cmp.Or(previewSetting(src, svc, "POSTGRES_USER"), "postgres")
	case "mariadb":
		return cmp.Or(previewSetting(src, svc, "MARIADB_USER"), previewSetting(src, svc, "MYSQL_USER"))
	default:
		return previewSetting(src, svc, "MYSQL_USER")
	}
}

func previewBootstrap(src *loadedSource, svc *resourcev1.Service) string {
	if database.Repository(svc.GetApp().GetImage()) == "postgres" {
		return previewConfiguredUser(src, svc)
	}
	return "root"
}

func previewUnsafeSetting(src *loadedSource, svc *resourcev1.Service) string {
	app := proto.CloneOf(svc.GetApp())
	if app == nil {
		return ""
	}
	if app.Env == nil {
		app.Env = map[string]string{}
	}
	for key := range svc.GetVariables() {
		app.Env[key] = previewSetting(src, svc, key)
	}
	for key, ref := range svc.GetSecrets() {
		switch key {
		case "POSTGRES_HOST_AUTH_METHOD", "POSTGRES_INITDB_ARGS", "POSTGRES_INITDB_ARGS_FILE", "POSTGRES_INITDB_WALDIR", "POSTGRES_INITDB_WALDIR_FILE":
			return key
		}
		app.Env[key] = src.secrets[cmp.Or(ref, key)].spec.GetValue()
	}
	return backup.PreviewAuthSetting(app)
}

// The restore exists only on creation. On subsequent commits the generated
// bootstrap password (possibly a link password) or link bindings identify
// the database whose credentials must still be isolated.
func previewSeeded(ed *Edit, prior *resourcev1.Service, generated map[string]bool) bool {
	if ed.Restore != nil {
		return true
	}
	if prior == nil {
		return false
	}
	db, ok := database.FromSpec(prior)
	if !ok || !previewSQLDatabase(db.Engine.Name) {
		return false
	}
	root := prior.GetSecrets()[db.Engine.Password[0]]
	if root == previewRootSecret(ed.Ref.Scope, ed.Ref.Name) || generated[root] {
		return true
	}
	for key := range prior.GetSecrets() {
		if strings.HasPrefix(key, "DOCKWELL_PREVIEW_PASSWORD_") {
			return true
		}
	}
	return false
}

// Only a restore needs bootstrap credentials beyond the ordinary allowlist.
// Keep the original bindings on redeploy, without scheduling a second seed.
func previewDatabaseCredentials(in buildPreviewInput, src *loadedSource, services []Edit, generated map[string]bool, links *[]Edit) error {
	for i := range services {
		ed := &services[i]
		svc := ed.Spec.(*resourcev1.Service)
		found, ok := database.FromSpec(svc)
		if !ok || !previewSQLDatabase(found.Engine.Name) {
			continue
		}
		prior := src.priorServices[ed.Ref.Name]
		if !previewSeeded(ed, prior, generated) {
			continue
		}
		app := svc.GetApp()
		bootstrap := previewBootstrap(src, svc)
		logins := previewLogins(src, svc, in.SourceEnvID, ed.Ref.Name)
		for _, k := range []string{
			"POSTGRES_PASSWORD",
			"MYSQL_ROOT_PASSWORD", "MYSQL_ROOT_HOST", "MYSQL_USER", "MYSQL_PASSWORD",
			"MYSQL_ONETIME_PASSWORD", "MYSQL_ALLOW_EMPTY_PASSWORD", "MYSQL_RANDOM_ROOT_PASSWORD",
			"MARIADB_ROOT_PASSWORD", "MARIADB_ROOT_HOST", "MARIADB_USER", "MARIADB_PASSWORD",
			"MARIADB_ROOT_PASSWORD_HASH", "MARIADB_PASSWORD_HASH", "MARIADB_MYSQL_LOCALHOST_USER",
			"MARIADB_ALLOW_EMPTY_ROOT_PASSWORD", "MARIADB_RANDOM_ROOT_PASSWORD",
		} {
			for _, key := range []string{k, k + "_FILE"} {
				delete(app.Env, key)
				delete(svc.Variables, key)
				delete(svc.Secrets, key)
				svc.ShownEnv = slices.DeleteFunc(svc.ShownEnv, func(name string) bool { return name == key })
			}
		}
		if svc.Secrets == nil {
			svc.Secrets = map[string]string{}
		}
		if ed.Restore == nil {
			for key, secret := range prior.GetSecrets() {
				if key != found.Engine.Password[0] && !strings.HasPrefix(key, "DOCKWELL_PREVIEW_PASSWORD_") {
					continue
				}
				if secret == previewRootSecret(in.PreviewEnvID, ed.Ref.Name) {
					generated[secret] = true
				}
				if !generated[secret] {
					continue
				}
				svc.Secrets[key] = secret
			}
			continue
		}
		name := previewRootSecret(in.PreviewEnvID, ed.Ref.Name)
		for _, login := range logins {
			if login.user == bootstrap && generated[login.secret] {
				name = login.secret
				break
			}
		}
		if generated[name] {
			svc.Secrets[found.Engine.Password[0]] = name
			continue
		}
		generated[name] = true
		ref := resource.Ref{Kind: variable.SecretKind, Scope: in.PreviewEnvID, Name: name}
		if _, exists := src.existing[ref]; !exists {
			pw, err := generatePreviewPassword(32)
			if err != nil {
				return err
			}
			*links = append(*links, Edit{Ref: ref, Spec: &resourcev1.Secret{Value: pw}, ID: id.New(id.Secret), previewOwned: true})
		}
		svc.Secrets[found.Engine.Password[0]] = name
	}
	return nil
}

// previewSeeds only adds restores to a generation's creation. A redeploy
// keeps both the volume and the original result, even if a newer dump exists.
func (e *Engine) previewSeeds(ctx context.Context, in buildPreviewInput, src *loadedSource, services []Edit, vols map[string]string, res *PreviewPlanResult) error {
	if !in.CreateNewEnv {
		return nil
	}
	for _, link := range src.links {
		if other := link.spec.GetMeetsEnvironment(); other != "" && other != in.SourceEnvID {
			res.Seeds = append(res.Seeds, store.PreviewSeed{Service: "link/" + link.rec.Name, Result: "external_database"})
		}
	}
	for i := range services {
		ed := &services[i]
		svc := ed.Spec.(*resourcev1.Service)
		engine := database.Recognise(svc.GetApp().GetImage())
		if engine == nil {
			continue
		}
		db, ok := database.FromSpec(svc)
		seed := store.PreviewSeed{Service: ed.Ref.Name}
		server := in.Policy.GetServer()
		setting := previewUnsafeSetting(src, svc)
		for _, original := range src.services {
			if original.rec.Name == ed.Ref.Name {
				setting = cmp.Or(setting, previewUnsafeSetting(src, original.spec))
				break
			}
		}
		// A wrapper can hide a database from normal discovery. Still
		// explain the refused seed without scheduling a restore for it.
		if !ok && setting == "" {
			continue
		}
		switch {
		case in.BaseRepositoryID != in.HeadRepositoryID:
			seed.Result = "fork"
		case !in.Policy.GetSeed():
			seed.Result = "disabled"
		case in.PullRequest == 0 || in.BaseRepositoryID <= 0 || !slices.Contains(in.Capabilities, "seed"):
			seed.Result = "not_approved"
		case in.SourceProtected:
			seed.Result = "protected"
		case !previewSQLDatabase(engine.Name):
			seed.Result = "unsupported_engine"
		case setting != "":
			seed.Result = "unsafe_setting:" + setting
		case e.previewSanitizedSeed == nil || !e.previewSanitizedSeed(server):
			seed.Result = "update_agent"
		case db.Volume == "" || src.volumes[db.Volume].rec.ID == "":
			seed.Result = "no_data_volume"
		default:
			var b store.Backup
			err := e.db.View(ctx, func(tx *store.Tx) error {
				b, seed.Result = e.previewBackup(ctx, tx, in.SourceEnvID, server, ed.Ref.Name, svc, in.Policy.GetSeedLimitGib(), "")
				return nil
			})
			if err != nil {
				return err
			}
			if seed.Result == "" {
				seed.BackupID, seed.TakenAt = b.ID, b.StartedAt
				source := &agentv1.PreviewSeedSource{Sha256: b.SHA256, StoredBytes: b.SizeBytes, StorageIdentity: docker.PreviewStorageIdentity(in.PreviewEnvID, in.Generation, vols[db.Volume])}
				for _, login := range previewLogins(src, svc, in.SourceEnvID, ed.Ref.Name) {
					if login.user == previewBootstrap(src, svc) {
						continue
					}
					if svc.Secrets == nil {
						svc.Secrets = map[string]string{}
					}
					svc.Secrets[backup.PreviewPasswordBinding(len(source.Users))] = login.secret
					source.Users = append(source.Users, &agentv1.PreviewSeedUser{Name: login.user, Database: cmp.Or(login.db, login.user)})
				}
				ed.Restore = &resource.RestoreSource{Server: server, Backup: b.ID, From: resource.Ref{Kind: volume.Kind, Scope: in.SourceEnvID, Name: db.Volume}, PreviewSeed: source}
			}
		}
		res.Seeds = append(res.Seeds, seed)
	}
	return nil
}

func backupRefusal(b store.Backup, server, engine string, limit uint32) string {
	switch {
	case b.EnvironmentProtected == nil || b.ExclusiveOwner == nil:
		return "unknown_origin"
	case *b.EnvironmentProtected:
		return "protected_backup"
	case !*b.ExclusiveOwner:
		return "shared_backup"
	case b.OneDatabase != "" || b.ForLink != "" || b.Method != resource.BackupDump || b.OldPrimaryCopy:
		return "not_cluster_dump"
	case b.OffServer || b.ServerID != server:
		return "different_server"
	case b.Database != engine:
		return "different_release"
	case b.SizeBytes <= 0 || b.SHA256 == "":
		return "backup_unavailable"
	case b.SizeBytes > int64(min(cmp.Or(limit, 2), 20))<<30:
		return "over_limit"
	}
	return ""
}

// previewBackup repeats discovery and the incoming-consumer check from
// backup capture against this transaction's snapshot. Unknown is never open.
func (e *Engine) previewBackup(ctx context.Context, tx *store.Tx, env, server, name string, target *resourcev1.Service, limit uint32, selected string) (store.Backup, string) {
	var none store.Backup
	unknown := "unknown_origin"
	svc, err := tx.GetResource(ctx, string(service.Kind), env, name)
	if err != nil || svc.Spec == nil {
		return none, unknown
	}
	decoded, err := e.decode(ctx, tx, store.InRevision(svc.ID, svc.Kind, svc.Revision), svc.Spec)
	if err != nil {
		return none, unknown
	}
	orig := decoded.(*resourcev1.Service)
	db, ok := database.FromSpec(orig)
	dst, valid := database.FromSpec(target)
	if !ok || !valid || orig.GetBuild() != nil || target.GetBuild() != nil || db.External || db.Volume == "" || db.Volume != dst.Volume || db.Engine != dst.Engine || !previewSQLDatabase(db.Engine.Name) {
		return none, "no_data_volume"
	}
	vol, err := tx.GetResource(ctx, string(volume.Kind), env, db.Volume)
	if err != nil || vol.Spec == nil {
		return none, unknown
	}
	for _, r := range []store.Resource{svc, vol} {
		servers, err := tx.Placement(ctx, r.ID, r.Revision)
		if err != nil || len(servers) != 1 || servers[0] != server {
			return none, "different_server"
		}
	}
	image := orig.GetApp().GetImage()
	deployments, err := tx.LatestDeployments(ctx, []string{svc.ID})
	if err != nil {
		return none, unknown
	}
	for i := range deployments[svc.ID] {
		d := &deployments[svc.ID][i]
		if d.State == store.DeploymentLive && d.Server == server && d.Digest != "" {
			image = resource.PinnedImage(image, d.Digest)
			break
		}
	}
	if !strings.Contains(image, "@sha256:") || image != target.GetApp().GetImage() {
		return none, "different_release"
	}
	if why := e.previewOwnership(ctx, tx, env, name, db.Volume); why != "" {
		return none, why
	}
	list, err := tx.ListBackups(ctx, store.BackupFilter{VolumeID: vol.ID, EnvironmentID: env})
	if err != nil {
		return none, unknown
	}
	reason := ""
	for i := range list {
		b := &list[i]
		if b.State != store.BackupDone || b.Volume != db.Volume || selected != "" && b.ID != selected {
			continue
		}
		why := backupRefusal(*b, server, db.Engine.Name, limit)
		if why == "" {
			return *b, ""
		}
		reason = cmp.Or(reason, why)
	}
	return none, cmp.Or(reason, "no_backup")
}

func (e *Engine) previewOwnership(ctx context.Context, tx *store.Tx, env, name, vol string) string {
	const unknown = "unknown_origin"
	// Even a sibling service could expose the volume while the loader runs.
	svcs, err := tx.ListResources(ctx, env, string(service.Kind))
	if err != nil {
		return unknown
	}
	for _, r := range svcs {
		if r.Spec == nil || r.Name == name {
			continue
		}
		spec, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return unknown
		}
		for _, m := range spec.(*resourcev1.Service).GetApp().GetMounts() {
			if m.GetVolume() == vol {
				return "shared_database"
			}
		}
	}
	links, err := tx.ListKind(ctx, "link")
	if err != nil {
		return unknown
	}
	for _, r := range links {
		if r.Spec == nil || r.Scope == env {
			continue
		}
		var l resourcev1.Link
		if proto.Unmarshal(r.Spec, &l) != nil {
			return unknown
		}
		if l.GetMeetsEnvironment() == env && l.GetService() == name {
			return "shared_database"
		}
	}
	users, err := tx.ListResources(ctx, env, string(database.UserKind))
	if err != nil {
		return unknown
	}
	for _, r := range users {
		if r.Spec == nil {
			continue
		}
		var u resourcev1.DatabaseUser
		if proto.Unmarshal(r.Spec, &u) != nil {
			return unknown
		}
		if u.GetService() == name && u.GetShared() {
			return "shared_database"
		}
	}
	return ""
}

func checkSeedGuard(g *PreviewDeployGuard, env string, pr, gen uint32, base, head int64, commit string, caps []string) error {
	if !slices.Contains(store.SplitPreviewCapabilities(store.NormalizePreviewCapabilities(caps)), "seed") {
		return nil
	}
	if g == nil || !slices.Contains(g.Capabilities, "deploy") || !slices.Contains(g.Capabilities, "seed") || pr == 0 || base <= 0 || base != head || g.SourceEnvironmentID != env || g.PullRequest != pr || g.Generation != gen || g.BaseRepositoryID != base || g.HeadRepositoryID != head || g.Commit != commit || store.NormalizePreviewCapabilities(g.Capabilities) != store.NormalizePreviewCapabilities(caps) {
		return fault.New(ErrInvalid, "only a matching approval for a commit in this repository can seed a preview")
	}
	return nil
}

// Check the actual environment written by this proposal as well as the
// approved commit. A grant cannot be replayed into a different environment.
func verifyPreviewTarget(ctx context.Context, tx *store.Tx, g *PreviewDeployGuard, meta *previewProvenanceMeta) error {
	if err := VerifyPreviewDeployGuard(ctx, tx, g); err != nil {
		return err
	}
	if g != nil && slices.Contains(g.Capabilities, "seed") {
		p, err := tx.GetPreview(ctx, g.PreviewID)
		if err != nil || meta == nil || p.EnvironmentID != meta.EnvironmentID || meta.Generation != g.Generation {
			return ErrPreviewDeployBlocked
		}
	}
	return nil
}

// admitPreviewSeed runs immediately before the agent call, including on
// resume. Authorization and admission are one serialized store operation.
func (e *Engine) admitPreviewSeed(ctx context.Context, g *PreviewDeployGuard, step resource.Step, svc *resourcev1.Service, source resource.RestoreSource) (resource.RestoreSource, error) {
	p := proto.CloneOf(source.PreviewSeed)
	source.PreviewSeed = p
	if g == nil || !slices.Contains(g.Capabilities, "seed") || g.SourceEnvironmentID != source.From.Scope || g.BaseRepositoryID <= 0 || g.HeadRepositoryID != g.BaseRepositoryID || step.Restore == nil || !svc.GetPreview() {
		return source, ErrPreviewDeployBlocked
	}
	err := e.db.Update(ctx, func(tx *store.Tx) error {
		if err := VerifyPreviewDeployGuard(ctx, tx, g); err != nil {
			return err
		}
		prev, err := tx.GetPreview(ctx, g.PreviewID)
		if err != nil || prev.EnvironmentID != step.Ref.Scope || store.PreviewIsClosed(prev.State) {
			return ErrPreviewDeployBlocked
		}
		rec, err := tx.GetResourceByID(ctx, g.SourceEnvironmentID)
		var src resourcev1.Environment
		if err != nil || proto.Unmarshal(rec.Spec, &src) != nil || scope.Protected(rec.Name, &src) || !src.GetPreviews().GetSeed() || src.GetPreviews().GetServer() != source.Server {
			return ErrPreviewDeployBlocked
		}
		b, reason := e.previewBackup(ctx, tx, g.SourceEnvironmentID, source.Server, step.Ref.Name, svc, src.GetPreviews().GetSeedLimitGib(), source.Backup)
		if reason == "" && (b.SHA256 != p.GetSha256() || b.SizeBytes != p.GetStoredBytes()) {
			reason = "backup_unavailable"
		}
		p.EmptyReason = cmp.Or(reason, step.Restore.PreviewEmptyReason)
		if p.EmptyReason != "" {
			return nil
		}
		others, ok, err := tx.ReservePreviewSeed(ctx, source.Change, step.Ref.Scope, step.Ref.Name, source.Server, step.Restore.PreviewSeedBytes, step.Restore.PreviewFreeBytes)
		if err != nil {
			return err
		}
		if !ok {
			p.EmptyReason = "insufficient_space"
		} else {
			p.ReservedBytes = step.Restore.PreviewSeedBytes
			p.OtherReservedBytes = others
		}
		return nil
	})
	return source, err
}
