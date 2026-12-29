package apidoc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
)

// Change describes one backwards-incompatible change on a stable operation.
type Change struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	At     string `json:"at"`
	Reason string `json:"reason"`
}

// ReadSnapshot accepts Matrix's stable-only artifact, not the full route index
// or third-party OpenAPI. Unknown fields error rather than weakening the gate.
func ReadSnapshot(r io.Reader) (Document, error) {
	const limit = 32 << 20
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return Document{}, err
	}
	if len(data) > limit {
		return Document{}, fmt.Errorf("stable snapshot exceeds %d bytes", limit)
	}
	var doc Document
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil {
		return doc, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return doc, fmt.Errorf("expected a single stable snapshot JSON value")
	}
	if doc.OpenAPI != "3.0.3" || doc.Snapshot != SnapshotV1 || doc.Paths == nil || doc.Info.Version == "" {
		return doc, fmt.Errorf("expected a %s OpenAPI 3.0.3 snapshot with paths and a version", SnapshotV1)
	}
	ids := map[string]bool{}
	for _, path := range keys(doc.Paths) {
		methods := doc.Paths[path]
		if !strings.HasPrefix(path, "/") || len(methods) == 0 {
			return doc, fmt.Errorf("invalid stable snapshot path %q", path)
		}
		for _, method := range keys(methods) {
			op := methods[method]
			if op.Stability != Stable || op.OperationID == "" || ids[op.OperationID] || len(op.Responses) == 0 || op.Security == nil {
				return doc, fmt.Errorf("invalid stable operation %s %s", method, path)
			}
			ids[op.OperationID] = true
			if op.Deprecated {
				from, firstErr := time.Parse(time.RFC3339, op.DeprecatedAt)
				to, lastErr := time.Parse(time.RFC3339, op.SunsetAt)
				if firstErr != nil || lastErr != nil || (Sunset{DeprecatedAt: from, At: to, Since: op.DeprecatedSince, NotBefore: op.SunsetVersion}).validate() != nil {
					return doc, fmt.Errorf("invalid deprecation metadata on %s %s", method, path)
				}
			}
			if op.RequestBody != nil {
				if len(op.RequestBody.Content) == 0 {
					return doc, fmt.Errorf("empty request content on %s %s", method, path)
				}
				for _, media := range op.RequestBody.Content {
					if media.Schema == nil {
						return doc, fmt.Errorf("missing request schema on %s %s", method, path)
					}
				}
			}
			success := false
			for status, response := range op.Responses {
				if len(status) == 3 && status[0] == '2' && (status == "204" || len(response.Content) > 0) {
					success = true
				}
				for _, media := range response.Content {
					if media.Schema == nil {
						return doc, fmt.Errorf("missing %s response schema on %s %s", status, method, path)
					}
				}
			}
			if !success {
				return doc, fmt.Errorf("missing success schema on %s %s", method, path)
			}
		}
	}
	return doc, nil
}

func keys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

type changeAt func(at, reason string)

// Compare compares base to candidate, not the reverse. Additions are allowed;
// removals are incompatible on the same API major even after the sunset floor.
func Compare(base, candidate Document) []Change {
	out := []Change{}
	for _, path := range keys(base.Paths) {
		for _, method := range keys(base.Paths[path]) {
			old := base.Paths[path][method]
			next, ok := candidate.Paths[path][method]
			add := func(at, reason string) {
				out = append(out, Change{Method: strings.ToUpper(method), Path: path, At: at, Reason: reason})
			}
			if !ok || next.Stability != Stable {
				add("operation", "stable operation removed or downgraded")
				continue
			}
			compareOperation(old, next, add)
		}
	}
	return out
}

func compareOperation(old, next Operation, add changeAt) {
	if old.OperationID != next.OperationID {
		add("operationId", "operation ID changed")
	}
	if !reflect.DeepEqual(old.Security, next.Security) || !sameAccess(old.Access, next.Access) {
		add("security", "authentication or documented permissions changed")
	}
	if old.Deprecated && (!next.Deprecated || old.DeprecatedAt != next.DeprecatedAt || old.DeprecatedSince != next.DeprecatedSince || sooner(next, old)) {
		add("deprecation", "previous deprecation notice removed, changed, or shortened")
	}
	oldParams, nextParams := parameters(old.Parameters), parameters(next.Parameters)
	for _, key := range keys(oldParams) {
		p, ok := nextParams[key]
		before := oldParams[key]
		switch {
		case !ok:
			add("parameters/"+key, "parameter removed")
		case !before.Required && p.Required:
			add("parameters/"+key, "parameter became required")
		}
		if ok && !maps.Equal(before.Schema, p.Schema) {
			add("parameters/"+key, "parameter schema changed")
		}
	}
	for _, key := range keys(nextParams) {
		if _, existed := oldParams[key]; !existed && nextParams[key].Required {
			add("parameters/"+key, "required parameter added")
		}
	}
	switch {
	case old.RequestBody == nil && next.RequestBody != nil && next.RequestBody.Required:
		add("requestBody", "required request body added")
	case old.RequestBody != nil && next.RequestBody == nil:
		add("requestBody", "request body removed")
	case old.RequestBody != nil && next.RequestBody != nil:
		if !old.RequestBody.Required && next.RequestBody.Required {
			add("requestBody", "request body became required")
		}
		compareContent("requestBody", old.RequestBody.Content, next.RequestBody.Content, true, add)
	}
	for _, code := range keys(old.Responses) {
		before := old.Responses[code]
		after, ok := next.Responses[code]
		where := "responses/" + code
		if !ok {
			add(where, "response status removed")
			continue
		}
		compareContent(where, before.Content, after.Content, false, add)
		for _, name := range keys(before.Headers) {
			h, ok := after.Headers[name]
			if !ok {
				add(where+"/headers/"+name, "response header removed")
			} else {
				compareSchema(where+"/headers/"+name, before.Headers[name].Schema, h.Schema, false, add)
			}
		}
	}
}

func compareContent(at string, old, next map[string]MediaType, request bool, add changeAt) {
	for _, kind := range keys(old) {
		where := at + "/content/" + kind
		n, ok := next[kind]
		if !ok {
			add(where, "media type removed")
			continue
		}
		compareSchema(where, old[kind].Schema, n.Schema, request, add)
	}
}

func compareSchema(at string, old, next *Schema, request bool, add changeAt) {
	if old == nil || next == nil {
		if old != next {
			add(at, "schema added or removed")
		}
		return
	}
	if old.Type != next.Type || old.Format != next.Format {
		add(at, "type or format changed")
	}
	if request && old.Nullable && !next.Nullable || !request && !old.Nullable && next.Nullable {
		add(at, "nullability changed incompatibly")
	}
	if request && (higher(next.MinLength, old.MinLength) || lower(next.MaxLength, old.MaxLength) || higher(next.Minimum, old.Minimum) || lower(next.Maximum, old.Maximum)) ||
		!request && (higher(old.MinLength, next.MinLength) || lower(old.MaxLength, next.MaxLength) || higher(old.Minimum, next.Minimum) || lower(old.Maximum, next.Maximum)) {
		add(at, "value bounds changed incompatibly")
	}
	for _, name := range keys(old.Properties) {
		where := at + "/properties/" + escape(name)
		target, ok := next.Properties[name]
		if !ok {
			add(where, "field removed")
			continue
		}
		compareSchema(where, old.Properties[name], target, request, add)
	}
	if request {
		for _, name := range next.Required {
			if !slices.Contains(old.Required, name) {
				add(at+"/properties/"+escape(name), "required request field added")
			}
		}
	} else {
		for _, name := range old.Required {
			if _, exists := next.Properties[name]; exists && !slices.Contains(next.Required, name) {
				add(at+"/properties/"+escape(name), "required response field became optional")
			}
		}
	}
	compareSchema(at+"/items", old.Items, next.Items, request, add)
	compareSchema(at+"/additionalProperties", old.AdditionalProperties, next.AdditionalProperties, request, add)
	if !reflect.DeepEqual(old.AnyOf, next.AnyOf) {
		add(at+"/anyOf", "schema alternatives changed")
	}
}

func escape(s string) string  { return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1") }
func higher(a, b *int64) bool { return a != nil && (b == nil || *a > *b) }
func lower(a, b *int64) bool  { return a != nil && (b == nil || *a < *b) }

func sooner(next, old Operation) bool {
	nv, _ := semver.StrictNewVersion(strings.TrimPrefix(next.SunsetVersion, "v"))
	ov, _ := semver.StrictNewVersion(strings.TrimPrefix(old.SunsetVersion, "v"))
	nt, ne := time.Parse(time.RFC3339, next.SunsetAt)
	ot, oe := time.Parse(time.RFC3339, old.SunsetAt)
	return nv == nil || ov == nil || nv.LessThan(ov) || ne != nil || oe != nil || nt.Before(ot)
}

func parameters(params []Parameter) map[string]Parameter {
	result := make(map[string]Parameter, len(params))
	for _, p := range params {
		name := p.Name
		if p.In == "header" {
			name = strings.ToLower(name)
		}
		result[p.In+"/"+name] = p
	}
	return result
}

func sameAccess(a, b Access) bool {
	if a.Public != b.Public || a.EnvScoped != b.EnvScoped || a.Inferred != b.Inferred {
		return false
	}
	sorted := func(s []string) []string { return slices.Sorted(slices.Values(s)) }
	groups := func(g [][]string) []string {
		out := make([]string, 0, len(g))
		for _, perms := range g {
			out = append(out, strings.Join(sorted(perms), "\x00"))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(sorted(a.Permissions), sorted(b.Permissions)) && slices.Equal(sorted(a.DataScopes), sorted(b.DataScopes)) && slices.Equal(groups(a.AnyOf), groups(b.AnyOf))
}
