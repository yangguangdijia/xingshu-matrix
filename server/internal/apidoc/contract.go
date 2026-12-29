package apidoc

import (
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/gin-gonic/gin"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
)

type Stability string

const (
	Stable   Stability = "stable"
	Beta     Stability = "beta"
	Internal Stability = "internal"
)

// Sunset records the notice and removal floor; configuring it never removes a route.
// Version strings are product release versions, not the /api/v1 path version.
type Sunset struct {
	DeprecatedAt time.Time
	At           time.Time
	Since        string
	NotBefore    string
}

func (d Sunset) validate() error {
	if d.DeprecatedAt.IsZero() || !d.At.After(d.DeprecatedAt) {
		return fmt.Errorf("Sunset must be after the deprecation date")
	}
	first, err := semver.StrictNewVersion(strings.TrimPrefix(d.Since, "v"))
	if err != nil || first.Prerelease() != "" || first.Metadata() != "" {
		return fmt.Errorf("invalid deprecation release %q", d.Since)
	}
	last, err := semver.StrictNewVersion(strings.TrimPrefix(d.NotBefore, "v"))
	if err != nil || last.Prerelease() != "" || last.Metadata() != "" {
		return fmt.Errorf("invalid sunset release %q", d.NotBefore)
	}
	if last.Major() != first.Major() || last.Minor() < first.Minor() || last.Minor()-first.Minor() < 2 {
		return fmt.Errorf("Sunset must allow two subsequent minor releases in the product major")
	}
	return nil
}

// Op annotates the handler's actual wire types. Resp is the data inside the
// standard success envelope, unless Raw is set. Typed nil pointers/slices can
// be supplied as shape examples without allocating values.
type Op struct {
	Stability    Stability
	Req          any
	Resp         any
	Status       int
	Params       []Parameter
	Errors       []int
	NonNullData  bool
	NonNullItems bool
	Raw          bool
	RequestUnion bool // MCP accepts one message or a batch.
	APITokenOnly bool // Handler authenticates independently of the API group.
	Sunset       *Sunset
}

type Registry struct {
	ops map[string]Op
}

func NewRegistry() *Registry { return &Registry{ops: make(map[string]Op)} }

func (r *Registry) Handle(g *gin.RouterGroup, method, relative string, op Op, handlers ...gin.HandlerFunc) {
	fullPath := g.BasePath()
	if relative != "" {
		fullPath = path.Join(fullPath, relative)
		if strings.HasSuffix(relative, "/") && !strings.HasSuffix(fullPath, "/") {
			fullPath += "/"
		}
	}
	key := method + " " + fullPath
	if r != nil {
		if _, exists := r.ops[key]; exists {
			panic("apidoc: duplicate contract for " + key)
		}
		if op.Stability != Stable && op.Stability != Beta && op.Stability != Internal {
			panic("apidoc: invalid stability for " + key)
		}
		if op.Stability == Stable && op.Resp == nil && op.Status != http.StatusNoContent {
			panic("apidoc: stable response schema required for " + key)
		}
		r.ops[key] = op
	}
	if op.Sunset != nil {
		sunset := *op.Sunset
		if err := sunset.validate(); err != nil {
			panic(fmt.Sprintf("apidoc: %s: %v", key, err))
		}
		head := func(c *gin.Context) {
			c.Header("Deprecation", "@"+strconv.FormatInt(sunset.DeprecatedAt.Unix(), 10))
			c.Header("Sunset", sunset.At.UTC().Format(http.TimeFormat))
			c.Next()
		}
		handlers = append([]gin.HandlerFunc{head}, handlers...)
	}
	g.Handle(method, relative, handlers...)
}

func Query(name, kind string) Parameter {
	return Parameter{Name: name, In: "query", Schema: map[string]string{"type": kind}}
}

func HeaderParameter(name string) Parameter {
	return Parameter{Name: name, In: "header", Schema: map[string]string{"type": "string"}}
}

func PageParams(filters ...Parameter) []Parameter {
	return append([]Parameter{Query("page", "integer"), Query("page_size", "integer"), Query("size", "integer")}, filters...)
}

func (spec Op) apply(op *Operation) {
	op.Stability = spec.Stability
	op.Parameters = append(op.Parameters, spec.Params...)
	if spec.APITokenOnly {
		op.Access.Public = false
		op.Security = []map[string][]string{{"apiTokenAuth": {}}}
	}
	if spec.Req != nil {
		s := schemaOf(spec.Req, true)
		if spec.RequestUnion {
			s = &Schema{AnyOf: []*Schema{s, {Type: "array", Items: s}}}
		}
		op.RequestBody = &RequestBody{Required: true, Content: jsonContent(s)}
	}
	status := spec.Status
	if status == 0 {
		status = http.StatusOK
	}
	delete(op.Responses, "200")
	r := Response{Description: http.StatusText(status)}
	if spec.Resp != nil {
		s := schemaOf(spec.Resp, false)
		if spec.NonNullData {
			s.Nullable = false
		}
		if spec.NonNullItems {
			if items := s.Properties["items"]; items != nil {
				items.Nullable = false
			}
		}
		if spec.RequestUnion {
			s = &Schema{AnyOf: []*Schema{s, {Type: "array", Items: s}}}
		}
		if !spec.Raw {
			s = envelopeSchema(s)
		}
		r.Content = jsonContent(s)
	}
	op.Responses[strconv.Itoa(status)] = r
	for _, code := range spec.Errors {
		s := schemaOf(httpx.Envelope{}, false)
		if spec.Raw {
			s = schemaOf(spec.Resp, false)
		}
		r := Response{Description: http.StatusText(code)}
		if code < 200 || code >= 300 {
			r.Content = jsonContent(s)
		}
		op.Responses[strconv.Itoa(code)] = r
	}
	if !spec.Raw {
		for _, code := range []string{"401", "403"} {
			if r, ok := op.Responses[code]; ok {
				r.Content = jsonContent(schemaOf(httpx.Envelope{}, false))
				op.Responses[code] = r
			}
		}
	}
	if d := spec.Sunset; d != nil {
		op.Deprecated = true
		op.DeprecatedAt = d.DeprecatedAt.UTC().Format(time.RFC3339)
		op.SunsetAt = d.At.UTC().Format(time.RFC3339)
		op.DeprecatedSince = d.Since
		op.SunsetVersion = d.NotBefore
		for code, r := range op.Responses {
			// Group authentication and the password gate can reject before route middleware.
			if code == "401" || code == "403" {
				continue
			}
			r.Headers = map[string]Header{
				"Deprecation": {Description: "RFC 9745 structured date (@Unix seconds)", Schema: &Schema{Type: "string"}},
				"Sunset":      {Description: "RFC 8594 HTTP-date", Schema: &Schema{Type: "string"}},
			}
			op.Responses[code] = r
		}
	}
}
