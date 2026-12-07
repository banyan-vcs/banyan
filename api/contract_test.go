package api_test

// The contract tests (T134, docs/operations/testing.md): the protobuf IDL is
// the contract, and these hold it against the server it describes. Four
// angles, one per test in this directory's contract_*_test.go files:
//
//   - the document holds together: every operation is identified, every
//     $ref resolves, every schema is used;
//   - forward: every documented operation reaches a handler (not the
//     mux's own 404, never a 405);
//   - reverse: every route the server registers or dispatches on is
//     documented;
//   - conformance: what the server answers on a seeded repository
//     validates against the documented schemas, strictly.
//
// The validator is in schema_test.go.

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/api"
)

// operation is one documented operation.
type operation struct {
	Method string // lower case
	Path   string
	Op     map[string]any
	Tier   string
}

// httpMethods are the path-item keys that name an operation.
var httpMethods = map[string]bool{"get": true, "post": true, "put": true, "delete": true, "patch": true, "head": true, "options": true}

// loadContract decodes the committed JSON, the bytes the gateway serves.
func loadContract(t *testing.T) map[string]any {
	t.Helper()
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(api.OpenAPIJSON()))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&doc))
	return doc
}

func schemasOf(doc map[string]any) map[string]any {
	m, _ := lookup(doc, "components", "schemas").(map[string]any)
	return m
}

// operations lists every operation, by path then method.
func operations(doc map[string]any) []operation {
	var out []operation
	paths, _ := doc["paths"].(map[string]any)
	for path, item := range paths {
		item, _ := item.(map[string]any)
		for method, op := range item {
			if !httpMethods[method] {
				continue
			}
			tier, _ := item["x-banyan-tier"].(string)
			out = append(out, operation{Method: method, Path: path, Op: op.(map[string]any), Tier: tier})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Method < out[j].Method
	})
	return out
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

// parameters lists an operation's parameters of one location.
func parameters(op map[string]any, in string) []map[string]any {
	var out []map[string]any
	for _, p := range list(op["parameters"]) {
		if m, ok := p.(map[string]any); ok && m["in"] == in {
			out = append(out, m)
		}
	}
	return out
}

// successCode answers the one 2xx an operation documents.
func successCode(op map[string]any) string {
	resp, _ := op["responses"].(map[string]any)
	for _, code := range sortedKeysOf(resp) {
		if strings.HasPrefix(code, "2") {
			return code
		}
	}
	return ""
}

// anonymous reports whether the operation is reachable without credentials.
func anonymous(op map[string]any) bool {
	sec := list(op["security"])
	return len(sec) == 1 && len(sec[0].(map[string]any)) == 0
}

// concrete fills a path template. A segment a value does not cover keeps
// its braces, so a missing value shows up in the failure.
func concrete(path string, values map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] != '{' {
			b.WriteByte(path[i])
			continue
		}
		end := strings.IndexByte(path[i:], '}')
		if end < 0 {
			b.WriteByte(path[i])
			continue
		}
		name := path[i+1 : i+end]
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name = name[:eq]
		}
		if v, ok := values[name]; ok {
			b.WriteString(v)
		} else {
			b.WriteString(path[i : i+end+1])
		}
		i += end
	}
	return b.String()
}

// requestFor builds one concrete request for an operation: path parameters
// and query parameters from values, and the smallest body the request
// schema requires.
func requestFor(schemas map[string]any, op operation, values map[string]string) *http.Request {
	target := concrete(op.Path, values)
	q := url.Values{}
	for _, p := range parameters(op.Op, "query") {
		name := p["name"].(string)
		if v, ok := values[name]; ok {
			q.Set(name, v)
		}
	}
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	var body []byte
	if schema := requestSchemaOf(schemas, op); schema != nil {
		body, _ = json.Marshal(sample(schemas, schema, values))
	}
	req := httptest.NewRequest(strings.ToUpper(op.Method), "http://contract"+target, bytes.NewReader(body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// requestSchemaOf answers the schema of the JSON request body, or nil.
func requestSchemaOf(schemas map[string]any, op operation) map[string]any {
	m, _ := lookup(op.Op, "requestBody", "content", "application/json", "schema").(map[string]any)
	return m
}

// sample builds the smallest body a schema requires. A value the table
// knows by property name wins; the rest follow the type.
func sample(schemas map[string]any, schema any, values map[string]string) any {
	m, _ := schema.(map[string]any)
	if m == nil {
		return nil
	}
	if ref, ok := m["$ref"].(string); ok {
		return sample(schemas, schemas[strings.TrimPrefix(ref, "#/components/schemas/")], values)
	}
	switch m["type"] {
	case "object":
		out := map[string]any{}
		props, _ := m["properties"].(map[string]any)
		for _, name := range listOfKeys(m["required"]) {
			if v, ok := values[name]; ok {
				out[name] = v
				continue
			}
			out[name] = sample(schemas, props[name], values)
		}
		return out
	case "array":
		return []any{}
	case "string":
		if m["format"] == "byte" {
			return "eA==" // base64("x")
		}
		return "x"
	case "boolean":
		return false
	case "integer", "number":
		return json.Number("1")
	}
	return nil
}

// send drives one request through a handler without leaving the process.
func send(h http.Handler, req *http.Request, user, pass string) *httptest.ResponseRecorder {
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// bodyJSON decodes a response body, numbers kept exact.
func bodyJSON(t *testing.T, rec *httptest.ResponseRecorder) any {
	t.Helper()
	var v any
	dec := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("response is not JSON (%d): %q", rec.Code, rec.Body.String())
	}
	return v
}

// isEnvelope reports whether a body is the gateway's error envelope.
func isEnvelope(rec *httptest.ResponseRecorder) bool {
	var v any
	if json.Unmarshal(rec.Body.Bytes(), &v) != nil {
		return false
	}
	_, ok := v.(map[string]any)["error"]
	return ok
}

// collectRefs gathers every $ref under v.
func collectRefs(v any, refs *[]string) {
	switch t := v.(type) {
	case map[string]any:
		if r, ok := t["$ref"].(string); ok {
			*refs = append(*refs, r)
		}
		for _, e := range t {
			collectRefs(e, refs)
		}
	case []any:
		for _, e := range t {
			collectRefs(e, refs)
		}
	}
}

// functionBody is the body of fn as the source under file spells it. The
// hand-written routers are the only list of what they dispatch on, so the
// reverse tests read them where they are written.
func functionBody(t *testing.T, file, fn string) *ast.BlockStmt {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	require.NoError(t, err)
	for _, decl := range f.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == fn && fd.Body != nil {
			return fd.Body
		}
	}
	t.Fatalf("%s: no function %s to read; the scan is broken", file, fn)
	return nil
}

func unquote(t *testing.T, lit *ast.BasicLit) string {
	t.Helper()
	v, err := strconv.Unquote(lit.Value)
	require.NoError(t, err)
	return v
}

// stringLiterals answers every string literal that pick selects while
// walking fn's body. A scan that finds nothing is itself a failure: the
// source moved and the check would pass for the wrong reason.
func stringLiterals(t *testing.T, file, fn string, pick func(ast.Node) ast.Expr) []string {
	t.Helper()
	var out []string
	ast.Inspect(functionBody(t, file, fn), func(n ast.Node) bool {
		if lit, ok := pick(n).(*ast.BasicLit); ok && lit.Kind == token.STRING {
			out = append(out, unquote(t, lit))
		}
		return true
	})
	require.NotEmpty(t, out, "%s: no literal found in %s; the scan is broken", file, fn)
	return out
}

func TestContractDocumentHoldsTogether(t *testing.T) {
	doc := loadContract(t)
	schemas := schemasOf(doc)
	require.Equal(t, "3.1.0", doc["openapi"])
	require.NotEmpty(t, lookup(doc, "info", "title"))
	require.NotEmpty(t, lookup(doc, "info", "description"))

	declaredTags := map[string]bool{}
	for _, tag := range list(doc["tags"]) {
		declaredTags[tag.(map[string]any)["name"].(string)] = true
	}

	ids := map[string]string{}
	ops := operations(doc)
	require.Greater(t, len(ops), 80, "the whole surface: gateway and web tiers")
	for _, op := range ops {
		where := strings.ToUpper(op.Method) + " " + op.Path
		id, _ := op.Op["operationId"].(string)
		require.NotEmpty(t, id, where)
		if other, seen := ids[id]; seen {
			t.Errorf("operationId %s is used by %s and %s", id, other, where)
		}
		ids[id] = where
		summary, _ := op.Op["summary"].(string)
		require.NotEmpty(t, summary, where+" has no summary")
		require.NotContains(t, summary, "\n", where)
		tags := list(op.Op["tags"])
		require.Len(t, tags, 1, where+" carries exactly one tag")
		require.True(t, declaredTags[tags[0].(string)], where+": tag %q is not declared", tags[0])
		require.NotNil(t, op.Op["security"], where+" has no security requirement")
		switch op.Tier {
		case "gateway":
			require.True(t, strings.HasPrefix(op.Path, "/api/v1/"), where+" is a gateway path")
		case "web":
			require.False(t, strings.HasPrefix(op.Path, "/api/v1/"), where+" is a web-tier path")
		default:
			t.Errorf("%s: tier %q", where, op.Tier)
		}
		if success := successCode(op.Op); success != "" {
			require.Contains(t, op.Op["responses"], "default", where+" has no default error")
		} else {
			// A redirect is its own success: no 2xx may stand next to it.
			require.Contains(t, op.Op["responses"], "302", where)
			require.Contains(t, op.Op["responses"], "default", where)
		}

		// The request body, when there is one, is a named schema that exists.
		if schema := requestSchemaOf(schemas, op); schema != nil {
			ref, _ := schema["$ref"].(string)
			require.True(t, strings.HasPrefix(ref, "#/components/schemas/"), where+": request body is inline")
			name := strings.TrimPrefix(ref, "#/components/schemas/")
			require.Contains(t, schemas, name, where+": request schema")
			// A body that is the whole request is named after the rpc. An
			// operation may split its request instead — some fields ride the
			// query string, the body is one declared message — and then the
			// body keeps that message's name (api/README.md).
			split := false
			for _, p := range list(op.Op["parameters"]) {
				param, _ := p.(map[string]any)
				split = split || param["in"] == "query"
			}
			require.True(t, strings.HasSuffix(name, "Request") || split,
				where+": request schema %s is neither named after an rpc nor the body of a split request", name)
		}
	}

	// Every $ref resolves, in the paths and in the schemas.
	var refs []string
	collectRefs(doc["paths"], &refs)
	collectRefs(schemas, &refs)
	for _, ref := range refs {
		require.Contains(t, schemas, strings.TrimPrefix(ref, "#/components/schemas/"), "dangling "+ref)
	}
	// Every schema is referenced by at least one operation: the IDL carries
	// no message the wire never shows.
	used := map[string]bool{}
	for _, ref := range refs {
		used[strings.TrimPrefix(ref, "#/components/schemas/")] = true
	}
	for name := range schemas {
		if !used[name] {
			t.Errorf("schema %s is declared but no operation references it", name)
		}
	}
}

// TestContractRequestSamplesAreAccepted makes sure the probe bodies are not
// rejected for their shape before they reach a handler: each sample
// validates against the schema it was built from.
func TestContractRequestSamplesAreAccepted(t *testing.T) {
	doc := loadContract(t)
	schemas := schemasOf(doc)
	for _, op := range operations(doc) {
		schema := requestSchemaOf(schemas, op)
		if schema == nil {
			continue
		}
		where := strings.ToUpper(op.Method) + " " + op.Path
		body := sample(schemas, schema, map[string]string{})
		if problems := validate(schemas, schema, body, where); len(problems) != 0 {
			t.Errorf("%s: its own sample fails: %v", where, problems)
		}
	}
}
