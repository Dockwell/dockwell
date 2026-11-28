// SPDX-License-Identifier: AGPL-3.0-only

package connection

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestCustomTemplate(t *testing.T) {
	t.Parallel()
	c := &resourcev1.ConnectionCustom{Fields: []*resourcev1.ConnectionCustomField{
		{Name: "host", Type: resourcev1.ConnectionCustomType_CONNECTION_CUSTOM_TYPE_TEXT, Value: "example.com"},
		{Name: "password", Type: resourcev1.ConnectionCustomType_CONNECTION_CUSTOM_TYPE_SECRET, SecretValue: proto.String("password{host}")},
		{Name: "key", Type: resourcev1.ConnectionCustomType_CONNECTION_CUSTOM_TYPE_FILE, FileValue: []byte("file")},
	}}
	c.Templates = map[string]string{"EXAMPLE": "{host}/{password}"}
	for _, test := range []struct {
		in, out string
		secret  bool
	}{
		{"https://{host}", "https://example.com", false},
		{"{{{password}}}@{host}", "{password{host}}@example.com", true},
	} {
		value, secret, err := CustomTemplate(c, test.in, false, true)
		if err != nil || value != test.out || secret != test.secret {
			t.Errorf("reading %q returned %q, secret %t, error %v", test.in, value, secret, err)
		}
	}
	for _, bad := range []string{"{missing}", "{host} {key}", "{host", "{host}}", "{{host}}", "{host.attr}", "{host()}"} {
		if _, _, err := CustomTemplate(c, bad, false, true); err == nil {
			t.Errorf("accepted invalid template %q", bad)
		}
	}
	c.Fields[1].SecretValue = proto.String("@:/?#% !~")
	value, secret, err := CustomTemplate(c, "{password}", true, true)
	if err != nil || !secret || value != "%40%3A%2F%3F%23%25%20%21~" {
		t.Errorf("URL part = %q, secret %t, error %v", value, secret, err)
	}
	oversized := strings.Repeat("{password}", 11)
	for _, input := range []string{"a", "bigger password", strings.Repeat("z", maxTemplateField)} {
		c.Fields[1].SecretValue = proto.String(input)
		if _, _, err := CustomTemplate(c, oversized, true, false); err == nil {
			t.Error("accepted a template whose public bound exceeds the value limit")
		}
	}
	c.Fields[0].Value = strings.Repeat("x", maxTemplateField+1)
	if err := validateCustom(c); err == nil {
		t.Error("accepted a saved template whose field exceeds its declared bound")
	}
}

func TestCustomFileKeepsOnlyAnOmittedFile(t *testing.T) {
	t.Parallel()
	field := &resourcev1.ConnectionCustomField{Name: "key", Type: resourcev1.ConnectionCustomType_CONNECTION_CUSTOM_TYPE_FILE}
	before := &resourcev1.ConnectionSpec{Custom: &resourcev1.ConnectionCustom{Fields: []*resourcev1.ConnectionCustomField{proto.CloneOf(field)}}}
	before.Custom.Fields[0].FileValue = []byte{0, 0xff}
	after := &resourcev1.ConnectionSpec{Custom: &resourcev1.ConnectionCustom{Fields: []*resourcev1.ConnectionCustomField{field}}}
	keepCustom(before, after)
	if !proto.Equal(before, after) {
		t.Error("the edit did not keep the uploaded file")
	}
	field.FileValue = []byte{}
	keepCustom(before, after)
	if len(field.GetFileValue()) != 0 {
		t.Error("an explicitly cleared file was kept")
	}
	field.FileValue = make([]byte, resource.MaxSecretFileBytes+1)
	if err := validateCustom(after.GetCustom()); err == nil {
		t.Error("accepted a file larger than 64 KiB")
	}
}
