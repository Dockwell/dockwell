// SPDX-License-Identifier: AGPL-3.0-only

package connection

import (
	"errors"
	"fmt"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

const (
	maxTemplateText = 4096
	// Leave room for the environment name inside Linux's per-string limit.
	maxTemplateResult = 120 << 10
	// By naming a field in a saved template, the connection's administrator sets
	// this public bound on that field. Other fields keep their existing limit.
	maxTemplateField = 4 << 10
)

type templatePart struct {
	text  string
	field bool
}

func parseCustomTemplate(text string) ([]templatePart, error) {
	if text == "" || len(text) > maxTemplateText || strings.ContainsRune(text, 0) {
		return nil, fmt.Errorf("use a template of 1 to %d bytes with no zero byte", maxTemplateText)
	}
	var parts []templatePart
	fields := false
	badBrace := errors.New("write a field as {name} and a literal brace as {{ or }}")
	for text != "" {
		i := strings.IndexAny(text, "{}")
		switch {
		case i < 0:
			parts = append(parts, templatePart{text: text})
			text = ""
		case i > 0:
			parts = append(parts, templatePart{text: text[:i]})
			text = text[i:]
		case strings.HasPrefix(text, "{{") || strings.HasPrefix(text, "}}"):
			parts = append(parts, templatePart{text: text[:1]})
			text = text[2:]
		case text[0] == '{':
			name, tail, ok := strings.Cut(text[1:], "}")
			if !ok || !ValidCustomFieldName(name) {
				return nil, badBrace
			}
			fields = true
			parts = append(parts, templatePart{text: name, field: true})
			text = tail
		default:
			return nil, badBrace
		}
	}
	if !fields {
		return nil, errors.New("a template needs at least one connection field written as {name}")
	}
	return parts, nil
}

// templateFields finds the bounds declared by saved templates. It uses template
// text alone, so a project's mapping request learns nothing from field contents.
func templateFields(c *resourcev1.ConnectionCustom) map[string]bool {
	names := map[string]bool{}
	for _, template := range c.GetTemplates() {
		parts, _ := parseCustomTemplate(template)
		for _, part := range parts {
			if part.field {
				names[part.text] = true
			}
		}
	}
	return names
}

func checkTemplateFieldValues(c *resourcev1.ConnectionCustom) error {
	bounded := templateFields(c)
	for _, field := range c.GetFields() {
		if bounded[field.GetName()] && len(field.GetValue())+len(field.GetSecretValue()) > maxTemplateField {
			return fmt.Errorf("%s is used by a saved template and takes up to %d KiB. Shorten the value or remove it from the template", field.GetName(), maxTemplateField>>10)
		}
	}
	return nil
}

// CustomTemplate validates a fixed template, reports whether it reads a secret,
// and, if render is set, writes its value. Files may only be read through mounts.
func CustomTemplate(c *resourcev1.ConnectionCustom, template string, urlParts, render bool) (string, bool, error) {
	parts, err := parseCustomTemplate(template)
	if err != nil {
		return "", false, err
	}
	bounded := templateFields(c)
	var out strings.Builder
	secret, size := false, 0
	for _, part := range parts {
		if !part.field {
			size += len(part.text)
			if render {
				out.WriteString(part.text)
			}
			continue
		}
		field := customField(c, part.text)
		switch {
		case field == nil:
			return "", false, fmt.Errorf("the template names a missing field %s", part.text)
		case CustomFile(field):
			return "", false, fmt.Errorf("mount the file field %s to use it", part.text)
		}
		maxBytes := maxCustomValue
		if bounded[part.text] {
			maxBytes = maxTemplateField
		}
		if urlParts {
			maxBytes *= 3
		}
		size += maxBytes
		if size > maxTemplateResult {
			return "", false, errors.New("the template could exceed the limit for an environment variable. Use fewer fields or ask an admin to set up a template on the connection")
		}
		secret = secret || CustomSecret(field)
		if render {
			value := field.GetValue() + field.GetSecretValue()
			if urlParts {
				writeURLPart(&out, value)
			} else {
				out.WriteString(value)
			}
		}
	}
	if size > maxTemplateResult {
		return "", false, errors.New("the template could exceed the limit for an environment variable. Shorten its text")
	}
	return out.String(), secret, nil
}

// writeURLPart percent-encodes each byte outside RFC 3986's unreserved set.
func writeURLPart(out *strings.Builder, value string) {
	const hex = "0123456789ABCDEF"
	for i := range len(value) {
		b := value[i]
		switch {
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9',
			b == '-', b == '.', b == '_', b == '~':
			out.WriteByte(b)
		default:
			out.WriteByte('%')
			out.WriteByte(hex[b>>4])
			out.WriteByte(hex[b&15])
		}
	}
}

// CheckTemplateEncodings holds encoding choices to the declared template names.
func CheckTemplateEncodings(templates map[string]string, names []string) error {
	seen := map[string]bool{}
	for _, name := range names {
		if _, ok := templates[name]; !ok || seen[name] {
			return fmt.Errorf("choose an encoding once for each template. Check %s", name)
		}
		seen[name] = true
	}
	return nil
}
