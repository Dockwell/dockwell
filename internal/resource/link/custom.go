// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/resource/variable"
)

// CustomName gives each pair of app and connection one stable link per environment.
func CustomName(app, connectionName string) string {
	sum := sha256.Sum256([]byte(app + "\x00" + connectionName))
	return fmt.Sprintf("custom-%x", sum[:16])
}

// CustomValuePrefix marks the environment-scoped names of app-specific values.
const CustomValuePrefix = "DW_CUSTOM_"

// CustomValue keeps backing names apart when apps use the same environment name.
func CustomValue(link, env string) string {
	sum := sha256.Sum256([]byte(link + "\x00" + env))
	return fmt.Sprintf("%s%X", CustomValuePrefix, sum[:16])
}

// CustomDestination identifies a mapping by its app environment name or mount path.
func CustomDestination(s *resourcev1.LinkSet) string {
	if p := s.GetCustomFilePath(); p != "" {
		return p
	}
	return s.GetCustomEnv()
}

// CustomSource describes the field or template a mapping uses.
func CustomSource(s *resourcev1.LinkSet) string {
	if s.GetCustomTemplate() != "" {
		return s.GetCustomTemplate()
	}
	return s.GetCustomField()
}

// MatchesCustomRead verifies that a backing value reads exactly what its link sets.
func MatchesCustomRead(s *resourcev1.LinkSet, ref *resourcev1.ConnectionRef) bool {
	return ref != nil && s.GetCustomField() == ref.GetCustomField() && s.GetCustomTemplate() == ref.GetCustomTemplate() && s.GetCustomUrlParts() == ref.GetCustomUrlParts()
}

func validateToCustom(l *resourcev1.Link) error {
	if err := resource.CheckLabel("app", l.GetCustomApp(), "site"); err != nil {
		return err
	}
	if l.GetService() != "" || l.GetMeetsEnvironment() != "" || l.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_UNSPECIFIED ||
		len(l.GetAccepts()) != 0 || l.GetVersion() != "" || l.GetDatabaseName() != "" || l.GetUser() != "" || l.GetSetOnce() || l.GetDedicatedUser() ||
		l.GetPrefix() != "" || len(l.GetFeatures()) != 0 || l.GetSender() != "" || l.GetSenderName() != "" {
		return errors.New("a Custom link holds only its connection, app and field mappings")
	}
	sets := l.GetSets()
	if len(sets) == 0 || len(sets) > 2*connection.MaxCustomFields {
		return fmt.Errorf("map 1 to %d values from the Custom connection", 2*connection.MaxCustomFields)
	}
	names, fields := map[string]bool{}, map[string]bool{}
	destinations := map[string]bool{}
	var paths []string
	linkName := CustomName(l.GetCustomApp(), l.GetConnection())
	for _, s := range sets {
		to, field := CustomDestination(s), s.GetCustomField()
		if destinations[to] {
			return fmt.Errorf("map %s once", to)
		}
		destinations[to] = true
		if s.GetName() != CustomValue(linkName, to) ||
			s.GetPart() != resourcev1.LinkPart_LINK_PART_UNSPECIFIED || s.GetTemplate() != "" || s.GetTlsOn() != "" || s.GetTlsOff() != "" {
			return errors.New("use Add from a connection to map Custom fields")
		}
		env := s.GetCustomEnv()
		switch {
		case s.GetCustomFilePath() != "":
			if !path.IsAbs(to) || path.Clean(to) != to || !s.GetCustomSecret() || s.GetCustomTemplate() != "" || env != "" {
				return errors.New("map a file field to an absolute path in the app")
			}
			for _, other := range paths {
				if strings.HasPrefix(to, other+"/") || strings.HasPrefix(other, to+"/") {
					return fmt.Errorf("the secret file targets %s and %s overlap. Choose separate paths", to, other)
				}
			}
			paths = append(paths, to)
			env = s.GetCustomFileEnv()
		case env == "" || s.GetCustomFileEnv() != "":
			return errors.New("map the Custom value to an environment variable")
		}
		if env != "" {
			if err := variable.CheckName("environment variable", env); err != nil {
				return err
			}
			if names[env] {
				return fmt.Errorf("map %s once", env)
			}
			names[env] = true
		}
		if s.GetCustomTemplate() == "" {
			if s.GetCustomUrlParts() {
				return errors.New("choose URL part encoding on a Custom template")
			}
			if !connection.ValidCustomFieldName(field) || fields[field] {
				return fmt.Errorf("map each named field once. Check %s", field)
			}
			fields[field] = true
		} else if field != "" {
			return errors.New("a Custom mapping reads one field or a template")
		}
	}
	return nil
}
