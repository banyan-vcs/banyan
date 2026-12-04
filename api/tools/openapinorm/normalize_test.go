package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fixture writes hand-made per-file documents the way the generator would
// and runs the chain over them.
type fixture struct {
	t   *testing.T
	dir string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "banyan", "v1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, dir: dir}
}

// add writes one raw document under its file name.
func (f *fixture) add(name string, doc map[string]any) {
	f.t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, name+".openapi.json"), raw, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// merge runs loadRaw and merge over what was added.
func (f *fixture) merge() (map[string]any, error) {
	f.t.Helper()
	srcs, err := loadRaw(filepath.Dir(filepath.Dir(f.dir)))
	if err != nil {
		return nil, err
	}
	return merge(srcs)
}

// mustMerge fails the test on a merge error.
func (f *fixture) mustMerge() map[string]any {
	f.t.Helper()
	doc, err := f.merge()
	if err != nil {
		f.t.Fatalf("merge: %v", err)
	}
	return doc
}

// raw returns the temporary tree's root, where loadRaw starts.
func (f *fixture) raw() string {
	return filepath.Dir(filepath.Dir(f.dir))
}

// jsonSchema builds a JSON media-type object around a schema or a $ref.
func jsonSchema(v any) map[string]any {
	var schema any = v
	if s, ok := v.(string); ok {
		schema = map[string]any{"$ref": s}
	}
	return map[string]any{"application/json": map[string]any{"schema": schema}}
}

// inline is a request body schema the generator inlines at the operation.
func inline(properties map[string]any) map[string]any {
	return map[string]any{"content": jsonSchema(map[string]any{"type": "object", "properties": properties}), "required": true}
}

// op is a raw operation as the generator emits one: no security, a default
// 200, and optionally a request body.
func op(id string, body map[string]any) map[string]any {
	o := map[string]any{
		"operationId": id,
		"summary":     "Do it.",
		"tags":        []any{"T"},
		"responses": map[string]any{"200": map[string]any{
			"description": "A successful response.",
			"content":     jsonSchema(refBase + pkgPrefix + "OkResponse"),
		}},
	}
	if body != nil {
		o["requestBody"] = body
	}
	return o
}

// components carries the basic scheme and the two wire schemas every
// document in a fixture repeats (identical definitions are no conflict).
func components(extra map[string]any) map[string]any {
	schemas := map[string]any{
		pkgPrefix + "OkResponse":    map[string]any{"type": "object"},
		pkgPrefix + "ErrorResponse": map[string]any{"type": "object"},
	}
	for k, v := range extra {
		schemas[k] = v
	}
	return map[string]any{
		"securitySchemes": map[string]any{"basic": map[string]any{"type": "http", "scheme": "basic"}},
		"schemas":         schemas,
	}
}

// rootDoc is a document root: info, the basic scheme, the gateway tier and
// one anonymous operation.
func rootDoc() map[string]any {
	get := op("MetaService_GetProto", nil)
	get["security"] = []any{map[string]any{}}
	return map[string]any{
		"openapi":    "3.1.0",
		"info":       map[string]any{"title": "T", "version": "1", "description": "The root."},
		"tags":       []any{map[string]any{"name": "Meta"}},
		"paths":      map[string]any{"/api/v1/proto": map[string]any{"get": get}},
		"components": components(nil),
		"security":   []any{map[string]any{"basic": []any{}}},
		tierExt:      tierGateway,
	}
}

// authDoc is a second gateway file with one authenticated operation whose
// request body is inline.
func authDoc() map[string]any {
	return map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": "T", "version": "1"},
		"tags":    []any{map[string]any{"name": "Auth"}},
		"paths": map[string]any{
			"/api/v1/auth/tokens": map[string]any{"post": op("AuthService_CreateToken", inline(map[string]any{
				"name": map[string]any{"type": "string"},
			}))},
		},
		"components": components(map[string]any{pkgPrefix + "TokenScope": map[string]any{
			"type": "string", "enum": []any{"TOKEN_SCOPE_READ", "TOKEN_SCOPE_WRITE"},
		}}),
	}
}

// webDoc is a web-tier file: it declares its own scheme and requirement.
func webDoc() map[string]any {
	return map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": "T", "version": "1"},
		"paths": map[string]any{
			"/api/session": map[string]any{"get": op("SessionService_Get", nil)},
		},
		"components": map[string]any{
			"securitySchemes": map[string]any{"session": map[string]any{"type": "apiKey", "in": "cookie", "name": "banyan-sid"}},
			"schemas": map[string]any{
				pkgPrefix + "OkResponse":       map[string]any{"type": "object"},
				pkgPrefix + "ErrorResponse":    map[string]any{"type": "object"},
				pkgPrefix + "WebErrorResponse": map[string]any{"type": "object"},
			},
		},
		"security": []any{map[string]any{"session": []any{}}},
		tierExt:    tierWeb,
	}
}

// lookup walks a decoded document by keys and slice indices.
func lookup(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func TestMergeLowersOntoTheWire(t *testing.T) {
	f := newFixture(t)
	root, auth := rootDoc(), authDoc()
	create := lookup(auth, "paths", "/api/v1/auth/tokens", "post").(map[string]any)
	props := lookup(create, "requestBody", "content", "application/json", "schema", "properties").(map[string]any)
	props["scope"] = map[string]any{"$ref": refBase + pkgPrefix + "TokenScope"}
	props["days"] = map[string]any{"type": "integer", "format": "int32"}
	props["expires"] = map[string]any{"type": "string", "format": "int64"}
	f.add("auth", auth)
	f.add("meta", root)

	doc := f.mustMerge()

	if got := lookup(doc, "tags", 0, "name"); got != "Meta" {
		t.Errorf("tags start with %v, want the root file's Meta", got)
	}
	if got := lookup(doc, "tags", 1, "name"); got != "Auth" {
		t.Errorf("second tag = %v, want Auth", got)
	}
	if got := lookup(doc, "info", "description"); got != "The root." {
		t.Errorf("info.description = %v, want the root file's", got)
	}
	if got := lookup(doc, "paths", "/api/v1/proto", tierExt); got != tierGateway {
		t.Errorf("path tier = %v, want gateway", got)
	}
	if got := lookup(doc, "paths", "/api/v1/proto", "get", "security"); !reflect.DeepEqual(got, []any{map[string]any{}}) {
		t.Errorf("anonymous security = %v, want [{}]", got)
	}
	if got := lookup(doc, "paths", "/api/v1/proto", "get", "responses", "401"); got != nil {
		t.Errorf("anonymous operation gained a 401: %v", got)
	}
	if got := lookup(doc, "paths", "/api/v1/proto", "get", "responses", "default", "content", "application/json", "schema", "$ref"); got != refBase+"ErrorResponse" {
		t.Errorf("anonymous default = %v, want ErrorResponse", got)
	}

	tokens := lookup(doc, "paths", "/api/v1/auth/tokens", "post")
	if got := lookup(tokens, "security"); !reflect.DeepEqual(got, []any{map[string]any{"basic": []any{}}}) {
		t.Errorf("gateway default security = %v, want basic", got)
	}
	if got := lookup(tokens, "responses", "401", "content"); got != nil {
		t.Errorf("gateway 401 must carry no content (text/plain body), got %v", got)
	}
	if got := lookup(tokens, "responses", "403", "content", "application/json", "schema", "$ref"); got != refBase+"ErrorResponse" {
		t.Errorf("a gateway write documents its 403, got %v", got)
	}
	if got := lookup(doc, "paths", "/api/v1/proto", "get", "responses", "403"); got != nil {
		t.Errorf("a read gained a 403: %v", got)
	}
	if got := lookup(tokens, "requestBody", "content", "application/json", "schema", "$ref"); got != refBase+"CreateTokenRequest" {
		t.Errorf("request body ref = %v, want the lifted CreateTokenRequest", got)
	}
	schemas := lookup(doc, "components", "schemas").(map[string]any)
	want := []string{"CreateTokenRequest", "ErrorResponse", "OkResponse", "TokenScope"}
	if !reflect.DeepEqual(sortedKeys(schemas), want) {
		t.Errorf("schemas = %v, want %v", sortedKeys(schemas), want)
	}
	if got := lookup(schemas, "CreateTokenRequest", "properties", "scope", "$ref"); got != refBase+"TokenScope" {
		t.Errorf("ref inside a lifted request = %v, want the renamed TokenScope", got)
	}
	if got := lookup(schemas, "CreateTokenRequest", "properties", "expires", "type"); got != "integer" {
		t.Errorf("int64 inside a lifted request = %v, want integer", got)
	}
	if got := lookup(schemas, "CreateTokenRequest", "properties", "days", "type"); got != "integer" {
		t.Errorf("int32 type = %v, want integer", got)
	}
	if got := lookup(schemas, "TokenScope", "enum"); !reflect.DeepEqual(got, []any{"read", "write"}) {
		t.Errorf("TokenScope enum = %v, want wire values", got)
	}
	if got, _ := json.Marshal(doc); strings.Contains(string(got), pkgPrefix) {
		t.Error("the package prefix survived somewhere in the document")
	}
}

func TestMergeWebTier(t *testing.T) {
	f := newFixture(t)
	web := webDoc()
	f.add("meta", rootDoc())
	f.add("web", web)

	doc := f.mustMerge()

	session := lookup(doc, "paths", "/api/session", "get")
	if got := lookup(doc, "paths", "/api/session", tierExt); got != tierWeb {
		t.Errorf("path tier = %v, want web", got)
	}
	if got := lookup(session, "security"); !reflect.DeepEqual(got, []any{map[string]any{"session": []any{}}}) {
		t.Errorf("web security = %v, want the file's session requirement", got)
	}
	if got := lookup(session, "responses", "401", "content", "application/json", "schema", "$ref"); got != refBase+"WebErrorResponse" {
		t.Errorf("web 401 = %v, want WebErrorResponse", got)
	}
	if got := lookup(session, "responses", "default", "content", "application/json", "schema", "$ref"); got != refBase+"WebErrorResponse" {
		t.Errorf("web default = %v, want WebErrorResponse", got)
	}
	schemes := lookup(doc, "components", "securitySchemes").(map[string]any)
	if !reflect.DeepEqual(sortedKeys(schemes), []string{"basic", "session"}) {
		t.Errorf("schemes = %v, want basic and session", sortedKeys(schemes))
	}
}

// TestMergeSharedPath: two files may declare different methods of one path,
// which is one path item in the contract.
func TestMergeSharedPath(t *testing.T) {
	f := newFixture(t)
	root := rootDoc()
	root["paths"].(map[string]any)["/api/v1/auth/tokens"] = map[string]any{"get": op("MetaService_ListTokens", nil)}
	auth := authDoc()
	f.add("auth", auth)
	f.add("meta", root)

	doc := f.mustMerge()

	item := lookup(doc, "paths", "/api/v1/auth/tokens").(map[string]any)
	if len(item) != 3 { // get, post, x-banyan-tier
		t.Errorf("path item = %v, want get and post", sortedKeys(item))
	}
}

func TestMergeRefusesAmbiguity(t *testing.T) {
	// webWithoutRequirement declares no document-level security.
	webWithoutRequirement := webDoc()
	delete(webWithoutRequirement, "security")
	// webWithoutEnvelope authenticates but no longer declares the envelope
	// the default error answers.
	webWithoutEnvelope := webDoc()
	delete(webWithoutEnvelope["components"].(map[string]any)["schemas"].(map[string]any), pkgPrefix+"WebErrorResponse")

	cases := []struct {
		name   string
		mutate func(root, other map[string]any)
		other  func() map[string]any
		want   string
	}{
		{"no document root", func(root, other map[string]any) {
			root["info"] = map[string]any{"title": "T", "version": "1"}
		}, authDoc, "no document root"},
		{"two roots", func(root, other map[string]any) {
			other["info"] = map[string]any{"title": "T", "version": "1", "description": "Also root."}
		}, authDoc, "declared in both"},
		{"wrong openapi version", func(root, other map[string]any) {
			other["openapi"] = "3.0.3"
		}, authDoc, `openapi "3.0.3"`},
		{"operation in two files", func(root, other map[string]any) {
			root["paths"].(map[string]any)["/api/v1/auth/tokens"] = map[string]any{"post": op("MetaService_CreateToken", nil)}
		}, authDoc, "declared in two proto files"},
		{"path on both tiers", func(root, other map[string]any) {
			other["paths"].(map[string]any)["/api/v1/proto"] = map[string]any{"get": op("SessionService_GetProto", nil)}
		}, webDoc, "declared on both tiers"},
		{"schema conflict", func(root, other map[string]any) {
			other["components"].(map[string]any)["schemas"].(map[string]any)[pkgPrefix+"OkResponse"] = map[string]any{"type": "string"}
		}, authDoc, `schema "banyan.v1.OkResponse" is declared in two proto files`},
		{"scheme conflict", func(root, other map[string]any) {
			other["components"].(map[string]any)["securitySchemes"].(map[string]any)["basic"] = map[string]any{"type": "http", "scheme": "bearer"}
		}, authDoc, `security scheme "basic" is declared in two proto files`},
		{"tag conflict", func(root, other map[string]any) {
			other["tags"] = []any{map[string]any{"name": "Meta", "description": "Different."}}
		}, authDoc, `tag "Meta" is declared twice`},
		{"request schema conflict", func(root, other map[string]any) {
			root["paths"].(map[string]any)["/api/v1/other"] = map[string]any{"post": op("MetaService_CreateToken", inline(nil))}
		}, authDoc, "CreateTokenRequest"},
		{"request name underivable", func(root, other map[string]any) {
			other["paths"].(map[string]any)["/api/v1/auth/tokens"].(map[string]any)["post"].(map[string]any)["operationId"] = "CreateToken"
		}, authDoc, "names no rpc"},
		{"web tier without a requirement", func(root, other map[string]any) {},
			func() map[string]any { return webWithoutRequirement }, "declares no document-level security"},
		{"web tier without the envelope", func(root, other map[string]any) {},
			func() map[string]any { return webWithoutEnvelope }, "WebErrorResponse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			root, other := rootDoc(), tc.other()
			tc.mutate(root, other)
			f.add("meta", root)
			f.add("other", other)
			_, err := f.merge()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("merge error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoadRaw(t *testing.T) {
	t.Run("empty directory", func(t *testing.T) {
		if _, err := loadRaw(t.TempDir()); err == nil || !strings.Contains(err.Error(), "no *.openapi.json") {
			t.Fatalf("loadRaw(empty) = %v, want the no-documents error", err)
		}
	})
	t.Run("malformed document", func(t *testing.T) {
		f := newFixture(t)
		if err := os.WriteFile(filepath.Join(f.dir, "bad.openapi.json"), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadRaw(f.raw()); err == nil {
			t.Fatal("loadRaw accepted a truncated document")
		}
	})
	t.Run("package-nested output", func(t *testing.T) {
		// buf keeps the package path: gen/raw/banyan/v1/<file>.openapi.json.
		f := newFixture(t)
		f.add("meta", rootDoc())
		srcs, err := loadRaw(f.raw())
		if err != nil || len(srcs) != 1 || srcs[0].file != "meta" {
			t.Fatalf("loadRaw = %+v, %v, want the one nested document", srcs, err)
		}
	})
}

func TestResolveSecurity(t *testing.T) {
	schemes := map[string]any{"basic": map[string]any{}, "session": map[string]any{}}
	gateway := operation{method: "get", path: "/p", op: map[string]any{}, tier: tierGateway}
	web := operation{method: "get", path: "/p", op: map[string]any{}, tier: tierWeb}

	t.Run("operation wins", func(t *testing.T) {
		o := gateway
		o.op = map[string]any{"security": []any{map[string]any{}}}
		if err := resolveSecurity(o, schemes); err != nil {
			t.Fatal(err)
		}
		if got := o.op["security"]; !reflect.DeepEqual(got, []any{map[string]any{}}) {
			t.Errorf("security = %v, want the operation's own", got)
		}
	})
	t.Run("file level wins over the tier default", func(t *testing.T) {
		o := gateway
		o.op = map[string]any{}
		o.fileSecurity, o.hasFileSecurity = []any{map[string]any{"basic": []any{}, "session": []any{}}}, true
		if err := resolveSecurity(o, schemes); err != nil {
			t.Fatal(err)
		}
		if got := o.op["security"]; !reflect.DeepEqual(got, o.fileSecurity) {
			t.Errorf("security = %v, want the file's", got)
		}
	})
	t.Run("gateway default", func(t *testing.T) {
		o := gateway
		o.op = map[string]any{}
		if err := resolveSecurity(o, schemes); err != nil {
			t.Fatal(err)
		}
		if got := o.op["security"]; !reflect.DeepEqual(got, []any{map[string]any{"basic": []any{}}}) {
			t.Errorf("security = %v, want basic", got)
		}
	})
	t.Run("gateway without the scheme", func(t *testing.T) {
		o := gateway
		o.op = map[string]any{}
		if err := resolveSecurity(o, map[string]any{}); err == nil {
			t.Fatal("gateway default without a basic scheme must fail")
		}
	})
	t.Run("web without a file requirement", func(t *testing.T) {
		o := web
		o.op = map[string]any{}
		if err := resolveSecurity(o, schemes); err == nil || !strings.Contains(err.Error(), "declares no document-level security") {
			t.Fatalf("err = %v, want the missing web requirement error", err)
		}
	})
}

func TestAddUniversalErrors(t *testing.T) {
	new := func(tier, method string, security []any, responses map[string]any) operation {
		return operation{method: method, path: "/p", tier: tier, op: map[string]any{"security": security, "responses": responses}}
	}
	authenticated := []any{map[string]any{"basic": []any{}}}

	t.Run("gateway 401 is text", func(t *testing.T) {
		o := new(tierGateway, "post", authenticated, map[string]any{"200": map[string]any{}})
		if err := addUniversalErrors(o); err != nil {
			t.Fatal(err)
		}
		resp := o.op["responses"].(map[string]any)
		if _, ok := resp["401"].(map[string]any)["content"]; ok {
			t.Error("gateway 401 must not declare content")
		}
		if got := lookup(resp, "default", "content", "application/json", "schema", "$ref"); got != refBase+"ErrorResponse" {
			t.Errorf("default = %v, want ErrorResponse", got)
		}
		if got := lookup(resp, "403", "content", "application/json", "schema", "$ref"); got != refBase+"ErrorResponse" {
			t.Errorf("a gateway write documents its 403, got %v", got)
		}
	})
	t.Run("web 401 is the web envelope", func(t *testing.T) {
		o := new(tierWeb, "post", authenticated, map[string]any{"200": map[string]any{}})
		if err := addUniversalErrors(o); err != nil {
			t.Fatal(err)
		}
		resp := o.op["responses"].(map[string]any)
		if got := lookup(resp, "401", "content", "application/json", "schema", "$ref"); got != refBase+"WebErrorResponse" {
			t.Errorf("web 401 = %v, want WebErrorResponse", got)
		}
		if got := lookup(resp, "default", "content", "application/json", "schema", "$ref"); got != refBase+"WebErrorResponse" {
			t.Errorf("web default = %v, want WebErrorResponse", got)
		}
		if _, ok := resp["403"]; ok {
			t.Error("the web tier has no blanket 403")
		}
	})
	t.Run("a read gets no 403", func(t *testing.T) {
		o := new(tierGateway, "get", authenticated, map[string]any{"200": map[string]any{}})
		if err := addUniversalErrors(o); err != nil {
			t.Fatal(err)
		}
		if _, ok := o.op["responses"].(map[string]any)["403"]; ok {
			t.Error("a read gained a 403")
		}
	})
	t.Run("anonymous gets no 401", func(t *testing.T) {
		o := new(tierGateway, "post", []any{map[string]any{}}, map[string]any{"200": map[string]any{}})
		if err := addUniversalErrors(o); err != nil {
			t.Fatal(err)
		}
		resp := o.op["responses"].(map[string]any)
		if _, ok := resp["401"]; ok {
			t.Error("anonymous operation gained a 401")
		}
		if _, ok := resp["403"]; ok {
			t.Error("anonymous operation gained a 403: no credential means no rank gate")
		}
		if _, ok := resp["default"]; !ok {
			t.Error("anonymous operation lost the default error envelope")
		}
	})
	t.Run("declared codes are kept", func(t *testing.T) {
		o := new(tierGateway, "post", authenticated, map[string]any{
			"200":     map[string]any{},
			"401":     map[string]any{"description": "INVALID_CREDENTIALS: wrong user or password."},
			"403":     map[string]any{"description": "Own 403."},
			"default": map[string]any{"description": "Own."},
		})
		if err := addUniversalErrors(o); err != nil {
			t.Fatal(err)
		}
		resp := o.op["responses"].(map[string]any)
		if got := lookup(resp, "401", "description"); got != "INVALID_CREDENTIALS: wrong user or password." {
			t.Errorf("401 = %v, want the operation's own wording", got)
		}
		if got := lookup(resp, "403", "description"); got != "Own 403." {
			t.Errorf("403 = %v, want the operation's own wording", got)
		}
		if got := lookup(resp, "default", "description"); got != "Own." {
			t.Errorf("default = %v, want the operation's own wording", got)
		}
	})
	t.Run("no responses", func(t *testing.T) {
		o := new(tierGateway, "post", authenticated, nil)
		if err := addUniversalErrors(o); err == nil {
			t.Fatal("an operation without responses must fail")
		}
	})
}

func TestDeclaredSuccess(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []string
		keep  bool
	}{
		{"created", []string{"200", "201"}, false},
		{"accepted", []string{"200", "202"}, false},
		{"redirect", []string{"200", "302"}, false},
		{"plain", []string{"200", "404"}, true},
		{"own 409", []string{"200", "409"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses := map[string]any{}
			for _, c := range tc.codes {
				responses[c] = map[string]any{"description": c}
			}
			o := operation{method: "post", op: map[string]any{"responses": responses}}
			declaredSuccess(o)
			if _, has := responses["200"]; has != tc.keep {
				t.Errorf("codes %v: 200 present = %v, want %v", tc.codes, has, tc.keep)
			}
		})
	}
}

func TestLowerBody(t *testing.T) {
	httpBody := func() map[string]any {
		return map[string]any{"200": map[string]any{
			"description": "HttpBody boilerplate.",
			"content":     map[string]any{anyMedia: map[string]any{}},
		}}
	}
	t.Run("json", func(t *testing.T) {
		o := operation{method: "get", op: map[string]any{"summary": "The contract.", bodyExt: "application/json", "responses": httpBody()}}
		if err := lowerBody(o); err != nil {
			t.Fatal(err)
		}
		content := lookup(o.op, "responses", "200", "content").(map[string]any)
		if len(content) != 1 || len(content["application/json"].(map[string]any)["schema"].(map[string]any)) != 0 {
			t.Errorf("content = %v, want one free-form application/json", content)
		}
		if got := lookup(o.op, "responses", "200", "description"); got != "The contract." {
			t.Errorf("description = %v, want the summary", got)
		}
		if _, ok := o.op[bodyExt]; ok {
			t.Error("extension not removed")
		}
	})
	t.Run("text and binary", func(t *testing.T) {
		for media, want := range map[string]map[string]any{
			"text/plain":               {"type": "string"},
			"application/octet-stream": {"type": "string", "format": "binary"},
		} {
			o := operation{method: "get", op: map[string]any{"summary": "Raw.", bodyExt: media, "responses": httpBody()}}
			if err := lowerBody(o); err != nil {
				t.Fatal(err)
			}
			if got := lookup(o.op, "responses", "200", "content", media, "schema"); !reflect.DeepEqual(got, want) {
				t.Errorf("%s schema = %v, want %v", media, got, want)
			}
		}
	})
	t.Run("extension without HttpBody", func(t *testing.T) {
		o := operation{method: "get", op: map[string]any{bodyExt: "application/json", "responses": map[string]any{
			"200": map[string]any{"content": jsonSchema(refBase + "OkResponse")},
		}}}
		if err := lowerBody(o); err == nil {
			t.Fatal("x-banyan-body on a JSON response must fail")
		}
	})
	t.Run("HttpBody without extension", func(t *testing.T) {
		o := operation{method: "get", op: map[string]any{"responses": httpBody()}}
		if err := lowerBody(o); err == nil {
			t.Fatal("an HttpBody response without x-banyan-body must fail")
		}
	})
}

func TestLowerOptionalBody(t *testing.T) {
	t.Run("lowers", func(t *testing.T) {
		o := operation{method: "post", op: map[string]any{
			bodyOptionalExt: "true",
			"requestBody":   map[string]any{"required": true},
		}}
		if err := lowerOptionalBody(o); err != nil {
			t.Fatal(err)
		}
		if got := lookup(o.op, "requestBody", "required"); got != false {
			t.Errorf("required = %v, want false", got)
		}
		if _, ok := o.op[bodyOptionalExt]; ok {
			t.Error("extension not removed")
		}
	})
	t.Run("without a body", func(t *testing.T) {
		o := operation{method: "get", op: map[string]any{bodyOptionalExt: "true"}}
		if err := lowerOptionalBody(o); err == nil {
			t.Fatal("x-banyan-optional-body without a request body must fail")
		}
	})
}

func TestLowerInts(t *testing.T) {
	doc := map[string]any{
		"a": map[string]any{"type": "string", "format": "int64"},
		"b": map[string]any{"type": "integer", "format": "int32"},
		"c": map[string]any{"type": "string"},
		"d": []any{map[string]any{"type": "string", "format": "uint64"}},
	}
	lowerInts(doc)
	for key, want := range map[string]string{"a": "integer", "b": "integer", "c": "string", "d": "integer"} {
		var got any
		if key == "d" {
			got = lookup(doc, "d", 0, "type")
		} else {
			got = lookup(doc, key, "type")
		}
		if got != want {
			t.Errorf("%s type = %v, want %s", key, got, want)
		}
	}
}

func TestLowerEnums(t *testing.T) {
	t.Run("wire values", func(t *testing.T) {
		schemas := map[string]any{
			"MergeRequestState": map[string]any{"enum": []any{"MERGE_REQUEST_STATE_OPEN", "MERGE_REQUEST_STATE_MERGE_REQUEST_ONLY"}},
			"Plain":             map[string]any{"type": "string"},
		}
		if err := lowerEnums(schemas); err != nil {
			t.Fatal(err)
		}
		want := []any{"open", "merge-request-only"}
		if got := lookup(schemas, "MergeRequestState", "enum"); !reflect.DeepEqual(got, want) {
			t.Errorf("enum = %v, want %v", got, want)
		}
	})
	t.Run("member without the prefix", func(t *testing.T) {
		schemas := map[string]any{"TokenScope": map[string]any{"enum": []any{"READ"}}}
		err := lowerEnums(schemas)
		if err == nil || !strings.Contains(err.Error(), `"TOKEN_SCOPE_"`) {
			t.Fatalf("err = %v, want the missing-prefix error naming TOKEN_SCOPE_", err)
		}
	})
}

func TestEnumPrefix(t *testing.T) {
	for name, want := range map[string]string{
		"TokenScope":        "TOKEN_SCOPE_",
		"MergeRequestState": "MERGE_REQUEST_STATE_",
		"OK":                "OK_",
		"OAuth2":            "O_AUTH2_",
		"HTTPVerb":          "HTTP_VERB_",
		"Snake_case":        "SNAKE_CASE_",
	} {
		if got := enumPrefix(name); got != want {
			t.Errorf("enumPrefix(%s) = %q, want %q", name, got, want)
		}
	}
}

func TestDanglingRefs(t *testing.T) {
	okSchemas := map[string]any{"ErrorResponse": map[string]any{}}
	resolving := map[string]any{"/p": map[string]any{"get": map[string]any{"responses": map[string]any{
		"default": map[string]any{"content": jsonSchema(refBase + "ErrorResponse")},
	}}}}
	if err := danglingRefs(resolving, okSchemas); err != nil {
		t.Fatalf("resolvable refs failed: %v", err)
	}
	dangling := map[string]any{"/p": map[string]any{"get": map[string]any{
		"responses": map[string]any{"default": map[string]any{"content": jsonSchema(refBase + "Missing")}},
	}}}
	if err := danglingRefs(dangling, okSchemas); err == nil || !strings.Contains(err.Error(), "Missing") {
		t.Fatalf("err = %v, want the dangling ref named", err)
	}
}

func TestReflow(t *testing.T) {
	cases := []struct{ in, want string }{
		{"one line", "one line"},
		{"hard\nwrapped\nlines", "hard wrapped lines"},
		{"first\nparagraph\n\nsecond\nparagraph", "first paragraph\n\nsecond paragraph"},
		{"ends with blanks\n\n\n", "ends with blanks"},
		{"\n\nleading blanks", "leading blanks"},
		{"first\n\n\n\nmore blanks", "first\n\nmore blanks"},
		{"trailing spaces   \nkept?  ", "trailing spaces kept?"},
		// Indented lines are preformatted: blank lines inside survive.
		{"Example:\n\n    message X {\n      int32 a = 1;\n\n      int32 b = 2;\n    }\n\nAfter.",
			"Example:\n\n    message X {\n      int32 a = 1;\n\n      int32 b = 2;\n    }\n\nAfter."},
		{"line one\n    indented continues\nback to prose",
			"line one\n\n    indented continues\n\nback to prose"},
	}
	for _, tc := range cases {
		if got := reflow(tc.in); got != tc.want {
			t.Errorf("reflow(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTidyText(t *testing.T) {
	doc := map[string]any{
		"paths": map[string]any{"/p": map[string]any{"get": map[string]any{
			"summary":     "Two\nlines\nbecome one.",
			"description": "A\nparagraph.\n\nAnother.",
		}}},
		"components": map[string]any{"schemas": map[string]any{"S": map[string]any{
			"description": "Hard\nwrapped field.",
		}}},
	}
	tidyText(doc)
	if got := lookup(doc, "paths", "/p", "get", "summary"); got != "Two lines become one." {
		t.Errorf("summary = %q", got)
	}
	if got := lookup(doc, "paths", "/p", "get", "description"); got != "A paragraph.\n\nAnother." {
		t.Errorf("description = %q", got)
	}
	if got := lookup(doc, "components", "schemas", "S", "description"); got != "Hard wrapped field." {
		t.Errorf("schema description = %q", got)
	}
}

func TestRunWritesTheSameDocumentTwice(t *testing.T) {
	// Each run starts from freshly written per-file documents: run removes
	// the raw tree when it is done, so a proto file that is gone leaves no
	// document behind to be merged.
	document := func() []byte {
		f := newFixture(t)
		f.add("meta", rootDoc())
		out := t.TempDir()
		if err := run(f.raw(), out); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(f.raw()); !os.IsNotExist(err) {
			t.Errorf("the raw tree outlived the run: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(out, "openapi.json"))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	first := document()
	if !json.Valid(first) || first[len(first)-1] != '\n' {
		t.Error("openapi.json must be valid JSON terminated by a newline")
	}
	if len(first) == 0 || string(first) != string(document()) {
		t.Error("two runs must write the same document")
	}
}

func TestRunReportsMissingRaw(t *testing.T) {
	err := run(filepath.Join(t.TempDir(), "nowhere"), t.TempDir())
	if err == nil {
		t.Fatal("run over a missing raw directory must fail")
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Errorf("err = %v (%T), want a path error naming the directory", err, err)
	}
}
