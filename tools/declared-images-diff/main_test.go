// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	cdx "github.com/CycloneDX/cyclonedx-go"
	godigest "github.com/opencontainers/go-digest"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

const (
	digest      = "sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"
	otherDigest = "sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b"
	mirrorYAML  = `images:
  - nats:2.10.21-alpine
  - example.com/op/agent:1.0.0
  - example.com/op/pinned@` + digest + `
  - example.com/op/locked:2.0@` + digest + `
components: []
`
	// workloadBOM has, in order: a fully qualified image the list carries by
	// its short name, a nested container pinned by tag and digest, a container
	// recorded only by name and version, a digest-only image, and a model
	// that is not a container.
	workloadBOM = `{
  "bomFormat": "CycloneDX",
  "specVersion": "1.6",
  "version": 1,
  "components": [
    {"type": "container", "bom-ref": "a", "name": "nats", "version": "2.10.21-alpine",
     "properties": [{"name": "image.reference", "value": "docker.io/library/nats:2.10.21-alpine"}]},
    {"type": "application", "bom-ref": "b", "name": "app", "components": [
      {"type": "container", "bom-ref": "c", "name": "agent",
       "properties": [{"name": "image.reference", "value": "example.com/op/agent:1.0.0@` + digest + `"}]}
    ]},
    {"type": "container", "bom-ref": "d", "name": "example.com/op/missing", "version": "2.0"},
    {"type": "container", "bom-ref": "e", "name": "pinned",
     "properties": [{"name": "image.reference", "value": "example.com/op/pinned@` + digest + `"}]},
    {"type": "machine-learning-model", "bom-ref": "f", "name": "llama"}
  ]
}`
)

// aibomList returns a Kubernetes list of AIBOMs, one per entry, each holding
// its BOM inline unless the entry is empty.
func aibomList(boms ...string) string {
	items := make([]string, 0, len(boms))
	for i, b := range boms {
		doc := `{"format": "CycloneDX", "truncated": true}`
		if b != "" {
			doc = `{"format": "CycloneDX", "inline": {"data": "` + base64.StdEncoding.EncodeToString([]byte(b)) + `"}}`
		}
		items = append(items, `{"metadata": {"namespace": "ns", "name": "w`+strconv.Itoa(i)+`"}, "status": {"bomDocument": `+doc+`}}`)
	}
	return `{"apiVersion": "v1", "kind": "List", "items": [` + strings.Join(items, ",") + `]}`
}

// cdxDoc returns a CycloneDX JSON document holding components.
func cdxDoc(components ...cdx.Component) string {
	b := cdx.NewBOM()
	b.Components = &components
	data, err := json.Marshal(b)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// container returns a CycloneDX container component whose name and bom-ref
// are name. A non-empty ref sets its image reference property, and a
// non-empty hash its SHA-256 hash.
func container(name, ref, hash string) cdx.Component {
	c := cdx.Component{Type: cdx.ComponentTypeContainer, BOMRef: name, Name: name}
	if hash != "" {
		c.Hashes = &[]cdx.Hash{{Algorithm: cdx.HashAlgoSHA256, Value: hash}}
	}
	if ref != "" {
		c.Properties = &[]cdx.Property{{Name: "k8s-aibom:image:reference", Value: ref}}
	}
	return c
}
func TestRun(t *testing.T) {
	extraBOM := cdxDoc(container("x", "busybox", ""))

	tests := []struct {
		name          string
		mirror        string
		aiboms        []string
		requireDigest bool
		want          []string
		wantTagOnly   []string
		wantCode      errors.ErrorCode // empty when no error is expected
		wantMsg       string
	}{
		{
			name:   "CycloneDX document",
			mirror: mirrorYAML, aiboms: []string{workloadBOM},
			want:        []string{"example.com/op/missing:2.0"},
			wantTagOnly: []string{"example.com/op/agent:1.0.0@" + digest},
		},
		{
			name:   "require digest reports a tag-only match as not covered",
			mirror: mirrorYAML, aiboms: []string{workloadBOM}, requireDigest: true,
			want: []string{"example.com/op/agent:1.0.0@" + digest, "example.com/op/missing:2.0"},
		},
		{
			name:   "AIBOM list, untagged image resolves to latest",
			mirror: mirrorYAML, aiboms: []string{aibomList(workloadBOM, extraBOM)},
			want:        []string{"busybox", "example.com/op/missing:2.0"},
			wantTagOnly: []string{"example.com/op/agent:1.0.0@" + digest},
		},
		{
			name:   "every running image covered",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(container("a", "docker.io/library/nats:2.10.21-alpine", ""),
				container("b", "example.com/op/locked:2.0@"+digest, ""))},
			want: []string{},
		},
		{
			name:   "digest from the component hash",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(container("a", "example.com/op/agent:1.0.0", godigest.Digest(otherDigest).Encoded()),
				container("b", "example.com/op/locked:2.0", godigest.Digest(otherDigest).Encoded()))},
			want:        []string{"example.com/op/locked:2.0@" + otherDigest},
			wantTagOnly: []string{"example.com/op/agent:1.0.0@" + otherDigest},
		},
		{
			name:   "untagged image with a component hash keeps the latest tag",
			mirror: "images: [busybox:latest]\n", aiboms: []string{cdxDoc(container("a", "busybox", godigest.Digest(digest).Encoded()))},
			wantTagOnly: []string{"busybox:latest@" + digest},
		},
		{
			name:   "k8s-aibom v1.7.0 reference property",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(container("a", "example.com/op/agent:1.0.0", ""),
				container("b", "example.com/op/sidecar:1.0", ""))},
			want: []string{"example.com/op/sidecar:1.0"},
		},
		{
			name:   "metadata.component subject and its nested containers",
			mirror: mirrorYAML, aiboms: []string{`{"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
  "metadata": {"component": {"type": "container", "bom-ref": "s", "name": "example.com/op/subject", "version": "3.0",
    "components": [{"type": "container", "bom-ref": "n", "name": "example.com/op/sidecar", "version": "1.0"}]}},
  "components": [{"type": "container", "bom-ref": "a", "name": "example.com/op/agent", "version": "1.0.0"}]}`},
			want: []string{"example.com/op/sidecar:1.0", "example.com/op/subject:3.0"},
		},
		{
			name:   "uppercase component hash",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(container("a", "example.com/op/pinned", strings.ToUpper(godigest.Digest(digest).Encoded())))},
		},
		{
			name:   "same tag, other digest",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(container("a", "example.com/op/locked:2.0@"+otherDigest, ""))},
			want: []string{"example.com/op/locked:2.0@" + otherDigest},
		},
		{
			name:   "empty AIBOM list fails closed",
			mirror: mirrorYAML, aiboms: []string{`{"apiVersion": "v1", "kind": "List", "items": []}`},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no -aibom input holds a running container image",
		},
		{
			name:   "BOM without containers fails closed",
			mirror: mirrorYAML, aiboms: []string{cdxDoc()},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no -aibom input holds a running container image",
		},
		{
			name:   "every input without containers fails closed",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(), `{"apiVersion": "v1", "kind": "List", "items": []}`},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no -aibom input holds a running container image",
		},
		{
			name:   "an input without containers among several is compared",
			mirror: mirrorYAML, aiboms: []string{aibomList(cdxDoc()), workloadBOM},
			want:        []string{"example.com/op/missing:2.0"},
			wantTagOnly: []string{"example.com/op/agent:1.0.0@" + digest},
		},
		{
			name:   "inline document that is not CycloneDX",
			mirror: mirrorYAML, aiboms: []string{aibomList(`{"components": [{"type": "container", "bom-ref": "a",
  "name": "docker.io/library/nats", "version": "2.10.21-alpine"}]}`)},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `bomFormat "" is not CycloneDX`,
		},
		{
			name:   "AIBOM without an inline BOM fails closed",
			mirror: mirrorYAML, aiboms: []string{aibomList(workloadBOM, "")},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "A truncated or ungenerated one cannot be compared",
		},
		{
			name:   "malformed component hash",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(container("a", "example.com/op/agent:1.0.0", "abc123"))},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `container component "a" SHA-256 hash "abc123"`,
		},
		{
			name:   "container with no reference",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(container("z", "", ""))},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "has no image reference",
		},
		{
			name:   "unrecognized document",
			mirror: mirrorYAML, aiboms: []string{`{"kind": "Pod"}`},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "neither a CycloneDX document nor a list of AIBOMs",
		},
		{
			name:   "not JSON",
			mirror: mirrorYAML, aiboms: []string{"images: []"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse JSON",
		},
		{
			name:   "parse error names the file",
			mirror: mirrorYAML, aiboms: []string{workloadBOM, "images: []"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "aibom1.json",
		},
		{
			name:   "invalid running image",
			mirror: mirrorYAML, aiboms: []string{cdxDoc(cdx.Component{Type: cdx.ComponentTypeContainer, BOMRef: "z", Name: "Bad:Ref", Version: "1"})},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `running image "Bad:Ref:1"`,
		},
		{
			name:   "empty mirror list",
			mirror: "images: []\n", aiboms: []string{workloadBOM},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "mirror list has no images",
		},
		{
			name:   "invalid mirror list image",
			mirror: "images: [\"Bad:Ref:1\"]\n", aiboms: []string{workloadBOM},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `mirror list image "Bad:Ref:1"`,
		},
		{
			name:   "malformed mirror list",
			mirror: "images: {", aiboms: []string{workloadBOM},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse mirror list",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{"mirror.yaml": []byte(tt.mirror)}
			for i, a := range tt.aiboms {
				files["aibom"+strconv.Itoa(i)+".json"] = []byte(a)
			}
			dir := providertest.WriteDir(t, files)
			var aiboms []string
			for i := range tt.aiboms {
				aiboms = append(aiboms, filepath.Join(dir, "aibom"+strconv.Itoa(i)+".json"))
			}
			got, err := run(filepath.Join(dir, "mirror.yaml"), aiboms, tt.requireDigest)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if !slices.Equal(got.uncovered, tt.want) {
				t.Errorf("run() uncovered = %v, want %v", got.uncovered, tt.want)
			}
			if !slices.Equal(got.tagOnly, tt.wantTagOnly) {
				t.Errorf("run() tagOnly = %v, want %v", got.tagOnly, tt.wantTagOnly)
			}
		})
	}
}

func TestRunInputErrors(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"mirror.yaml": []byte(mirrorYAML)})
	mirror := filepath.Join(dir, "mirror.yaml")
	huge := filepath.Join(dir, "huge.json")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.Truncate(defaults.MaxBOMBytes + 1); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	tests := []struct {
		name    string
		mirror  string
		aiboms  []string
		wantMsg string
	}{
		{"no inputs", "", nil, "are required"},
		{"no aibom", mirror, nil, "are required"},
		{"missing mirror list", filepath.Join(dir, "absent.yaml"), []string{huge}, "open"},
		{"missing aibom", mirror, []string{filepath.Join(dir, "absent.json")}, "open"},
		{"aibom not a regular file", mirror, []string{dir}, "is not a regular file"},
		{"aibom is a FIFO with no writer", mirror, []string{fifo}, "is not a regular file"},
		{"oversized aibom", mirror, []string{huge}, "exceeds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(tt.mirror, tt.aiboms, false)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestRunOpensPathThroughSymlink(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		"mirror.yaml":         []byte(mirrorYAML),
		"aibom.json":          []byte(cdxDoc()),
		"real/aibom.json":     []byte(workloadBOM),
		"real/inner/.gitkeep": nil,
	})
	if err := os.Symlink(filepath.Join(dir, "real", "inner"), filepath.Join(dir, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Joined by hand, since filepath.Join would drop the .. as text.
	aibom := filepath.Join(dir, "link") + "/../aibom.json"
	got, err := run(filepath.Join(dir, "mirror.yaml"), []string{aibom}, false)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if want := []string{"example.com/op/missing:2.0"}; !slices.Equal(got.uncovered, want) {
		t.Errorf("run() uncovered = %v, want %v", got.uncovered, want)
	}
}
