// openapinorm merges the per-file OpenAPI documents that protoc-gen-openapiv3
// emits and lowers the generator's protojson-flavoured output onto the
// server's wire facts. The protobuf IDL stays the contract; this program only
// reconciles what the generator cannot express (api/README.md lists the
// rules). Every rule is deterministic so the committed output can be checked
// by regenerating.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

const (
	tierGateway = "gateway"
	tierWeb     = "web"

	// pkgPrefix is stripped from component names: the IDL package names the
	// contract, a reader of the document does not need it on every schema.
	pkgPrefix = "banyan.v1."

	bodyExt = "x-banyan-body"
	// bodyOptionalExt marks an operation whose handler accepts an absent
	// request body; the generator marks every request body required.
	bodyOptionalExt = "x-banyan-optional-body"
	tierExt         = "x-banyan-tier"
	anyMedia        = "*/*"

	refBase = "#/components/schemas/"
)

// wideInts are the formats the generator renders as JSON strings because
// protojson does. The server answers with encoding/json, where every integer
// is a JSON number.
var wideInts = map[string]bool{
	"int64": true, "sint64": true, "sfixed64": true, "uint64": true, "fixed64": true,
}

// source is one raw per-file document.
type source struct {
	file string // proto file name without .openapi.json
	doc  map[string]any
}

// loadRaw reads every *.openapi.json under dir (buf keeps the proto package
// path: gen/raw/banyan/v1/), sorted by file name so the merge order never
// depends on the directory walk.
func loadRaw(dir string) ([]source, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".openapi.json") {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return nil, fmt.Errorf("no *.openapi.json under %s", dir)
	}
	var out []source
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, source{file: strings.TrimSuffix(filepath.Base(p), ".openapi.json"), doc: doc})
	}
	return out, nil
}

// operation is one HTTP operation plus what lowering needs to know about it.
type operation struct {
	method string
	path   string
	op     map[string]any
	tier   string
	// fileSecurity is the raw document's security requirement; hasFileSecurity
	// is false when the proto file declared none.
	fileSecurity    any
	hasFileSecurity bool
}

// merge builds the single contract: the document root's info, the union of
// paths, schemas, security schemes and tags, then the lowering rules.
// Conflicting declarations are errors, never silent wins.
func merge(srcs []source) (map[string]any, error) {
	root := -1
	for i, s := range srcs {
		if v, _ := s.doc["openapi"].(string); v != "3.1.0" {
			return nil, fmt.Errorf("%s: openapi %q, want 3.1.0", s.file, v)
		}
		if infoDescription(s.doc) != "" {
			if root >= 0 {
				return nil, fmt.Errorf("info.description is declared in both %s and %s: keep it in the document root only", srcs[root].file, s.file)
			}
			root = i
		}
	}
	if root < 0 {
		return nil, fmt.Errorf("no document root: one proto file must declare openapiv3_document.info.description")
	}

	paths := map[string]any{}
	schemas := map[string]any{}
	schemes := map[string]any{}
	var tags []any
	tagAt := map[string]int{}
	var ops []operation

	// The document root leads, so its tags are the first a reader meets; the
	// others keep their file order.
	ordered := make([]source, 0, len(srcs))
	for i := 0; i < len(srcs); i++ {
		ordered = append(ordered, srcs[(root+i)%len(srcs)])
	}

	for _, src := range ordered {
		tier := tierOf(src.doc)
		fileSecurity, hasFileSecurity := src.doc["security"]

		if p, ok := src.doc["paths"].(map[string]any); ok {
			for _, path := range sortedKeys(p) {
				item, ok := p[path].(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%s: path %s is not an object", src.file, path)
				}
				merged, ok := paths[path].(map[string]any)
				if !ok {
					merged = map[string]any{tierExt: tier}
					paths[path] = merged
				} else if merged[tierExt] != tier {
					return nil, fmt.Errorf("%s: path %s is declared on both tiers", src.file, path)
				}
				for _, method := range sortedKeys(item) {
					op, ok := item[method].(map[string]any)
					if !ok {
						return nil, fmt.Errorf("%s: %s %s is not an operation", src.file, strings.ToUpper(method), path)
					}
					if _, dup := merged[method]; dup {
						return nil, fmt.Errorf("%s %s is declared in two proto files", strings.ToUpper(method), path)
					}
					merged[method] = op
					ops = append(ops, operation{method: method, path: path, op: op, tier: tier,
						fileSecurity: fileSecurity, hasFileSecurity: hasFileSecurity})
				}
			}
		}
		if c, ok := src.doc["components"].(map[string]any); ok {
			if err := union(schemas, c["schemas"], src.file, "schema"); err != nil {
				return nil, err
			}
			if err := union(schemes, c["securitySchemes"], src.file, "security scheme"); err != nil {
				return nil, err
			}
		}
		for _, t := range listOf(src.doc["tags"]) {
			name, _ := t.(map[string]any)["name"].(string)
			if i, seen := tagAt[name]; seen {
				if !reflect.DeepEqual(tags[i], t) {
					return nil, fmt.Errorf("%s: tag %q is declared twice with different metadata", src.file, name)
				}
				continue
			}
			tagAt[name] = len(tags)
			tags = append(tags, t)
		}
	}

	if err := liftRequests(ops, schemas); err != nil {
		return nil, err
	}
	schemas = renameSchemas(schemas)
	walk(paths, refRewriter)
	walk(schemas, refRewriter)
	for _, o := range ops {
		if err := resolveSecurity(o, schemes); err != nil {
			return nil, fmt.Errorf("%s %s: %w", strings.ToUpper(o.method), o.path, err)
		}
		declaredSuccess(o)
		for _, step := range []func(operation) error{lowerBody, lowerOptionalBody, addUniversalErrors} {
			if err := step(o); err != nil {
				return nil, fmt.Errorf("%s %s: %w", strings.ToUpper(o.method), o.path, err)
			}
		}
	}
	lowerInts(paths)
	lowerInts(schemas)
	if err := lowerEnums(schemas); err != nil {
		return nil, err
	}
	if err := danglingRefs(paths, schemas); err != nil {
		return nil, err
	}

	components := map[string]any{"schemas": schemas}
	if len(schemes) > 0 {
		components["securitySchemes"] = schemes
	}
	doc := map[string]any{
		"openapi":    "3.1.0",
		"info":       srcs[root].doc["info"],
		"tags":       tags,
		"paths":      paths,
		"components": components,
	}
	tidyText(doc)
	return doc, nil
}

// tidyText reflows the comment text the generator copied with its hard line
// breaks: a description reads as paragraphs, a summary as one line.
func tidyText(v any) {
	walk(v, func(m map[string]any) {
		if s, ok := m["summary"].(string); ok {
			m["summary"] = strings.Join(strings.Fields(s), " ")
		}
		if d, ok := m["description"].(string); ok {
			m["description"] = reflow(d)
		}
	})
}

// reflow joins the hard-wrapped lines of a paragraph with single spaces and
// keeps blank lines as paragraph breaks. Indented lines are preformatted, as
// in Go and protobuf doc comments, and pass through verbatim.
func reflow(text string) string {
	var blocks []string // finished blocks
	var cur []string    // lines of the block being built
	pre := false        // the block being built is preformatted

	end := func() {
		for pre && len(cur) > 0 && cur[len(cur)-1] == "" {
			cur = cur[:len(cur)-1]
		}
		if len(cur) > 0 {
			if pre {
				blocks = append(blocks, strings.Join(cur, "\n"))
			} else {
				blocks = append(blocks, strings.Join(cur, " "))
			}
		}
		cur, pre = nil, false
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, " \t")
		switch {
		case line == "":
			if pre {
				cur = append(cur, line)
			} else {
				end()
			}
		case line[0] == ' ' || line[0] == '\t':
			if len(cur) > 0 && !pre {
				end()
			}
			pre = true
			cur = append(cur, line)
		default:
			if pre {
				end()
			}
			cur = append(cur, line)
		}
	}
	end()
	return strings.Join(blocks, "\n\n")
}

// infoDescription answers the document's declared description, if any.
func infoDescription(doc map[string]any) string {
	d, _ := doc["info"].(map[string]any)["description"].(string)
	return d
}

// tierOf reads the tier a raw document declares. Absent means gateway, the
// tier every proto file describes unless it says otherwise.
func tierOf(doc map[string]any) string {
	if t, _ := doc[tierExt].(string); t != "" {
		return t
	}
	return tierGateway
}

// union merges named objects (schemas, security schemes) into acc. The same
// name from two files must carry the same definition.
func union(acc map[string]any, v any, file, what string) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	for _, k := range sortedKeys(m) {
		if prev, seen := acc[k]; seen && !reflect.DeepEqual(prev, m[k]) {
			return fmt.Errorf("%s: %s %q is declared in two proto files with different definitions", file, what, k)
		}
		acc[k] = m[k]
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

func objOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// walk calls fn on every object of a decoded JSON tree.
func walk(v any, fn func(map[string]any)) {
	switch t := v.(type) {
	case map[string]any:
		fn(t)
		for _, k := range sortedKeys(t) {
			walk(t[k], fn)
		}
	case []any:
		for _, e := range t {
			walk(e, fn)
		}
	}
}

// renameSchemas strips the package prefix from component names.
func renameSchemas(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[strings.TrimPrefix(k, pkgPrefix)] = v
	}
	return out
}

// liftRequests names the request body schemas. The generator inlines them;
// under the rpc's name (rpc Foo takes FooRequest, a lint rule) they become
// components a client generator can type. Two operations deriving one name
// must agree on the definition.
func liftRequests(ops []operation, schemas map[string]any) error {
	for _, o := range ops {
		content := objOf(objOf(o.op["requestBody"])["content"])
		media := objOf(content["application/json"])
		schema := objOf(media["schema"])
		if schema == nil || schema["$ref"] != nil {
			continue
		}
		id, _ := o.op["operationId"].(string)
		_, method, ok := strings.Cut(id, "_")
		if !ok || method == "" {
			return fmt.Errorf("%s %s: the request body is inline and operationId %q names no rpc to derive a schema name from",
				strings.ToUpper(o.method), o.path, id)
		}
		name := method + "Request"
		if prev, seen := schemas[name]; seen && !reflect.DeepEqual(prev, schema) {
			return fmt.Errorf("%s %s: two operations derive the request schema %s with different definitions", strings.ToUpper(o.method), o.path, name)
		}
		schemas[name] = schema
		media["schema"] = map[string]any{"$ref": refBase + name}
	}
	return nil
}

// lowerOptionalBody applies x-banyan-optional-body: the generator marks every
// request body required, and the IDL says where an absent body is legal.
func lowerOptionalBody(o operation) error {
	if _, declared := o.op[bodyOptionalExt]; !declared {
		return nil
	}
	body := objOf(o.op["requestBody"])
	if body == nil {
		return fmt.Errorf("%s is declared but the operation takes no request body", bodyOptionalExt)
	}
	delete(o.op, bodyOptionalExt)
	body["required"] = false
	return nil
}

// refRewriter points every schema $ref at the renamed component.
func refRewriter(m map[string]any) {
	if r, ok := m["$ref"].(string); ok && strings.HasPrefix(r, refBase+pkgPrefix) {
		m["$ref"] = refBase + strings.TrimPrefix(r, refBase+pkgPrefix)
	}
}

// resolveSecurity gives every operation an explicit security list. The
// operation's own list wins, then its proto file's document-level
// requirement, then the tier default: the gateway tier requires the basic
// scheme.
func resolveSecurity(o operation, schemes map[string]any) error {
	if _, ok := o.op["security"]; ok {
		return nil
	}
	switch {
	case o.hasFileSecurity:
		o.op["security"] = o.fileSecurity
	case o.tier == tierGateway:
		if _, ok := schemes["basic"]; !ok {
			return fmt.Errorf("the gateway tier defaults to the basic scheme, but no proto file declares it")
		}
		o.op["security"] = []any{map[string]any{"basic": []any{}}}
	default:
		return fmt.Errorf("tier %q declares no document-level security requirement in its proto file", o.tier)
	}
	return nil
}

// anonymous reports whether an operation's security list is exactly one
// empty requirement: reachable with or without credentials.
func anonymous(op map[string]any) bool {
	sec := listOf(op["security"])
	return len(sec) == 1 && len(objOf(sec[0])) == 0
}

// addUniversalErrors documents what every operation answers when something
// unexpected breaks, and what an authenticated one answers when the credential
// is missing or bad. An operation that declared those codes keeps its own
// wording.
func addUniversalErrors(o operation) error {
	resp := objOf(o.op["responses"])
	if resp == nil {
		return fmt.Errorf("no responses to document the error envelope on")
	}
	envelope := "ErrorResponse"
	if o.tier == tierWeb {
		envelope = "WebErrorResponse"
	}
	if _, ok := resp["401"]; !ok && !anonymous(o.op) {
		if o.tier == tierGateway {
			// The gateway's authn wrapper answers text/plain and a challenge.
			resp["401"] = map[string]any{
				"description": "Unauthenticated. The body is text/plain and the response carries a WWW-Authenticate: Basic challenge.",
			}
		} else {
			resp["401"] = map[string]any{
				"description": "Not logged in.",
				"content":     jsonContent(refBase + envelope),
			}
		}
	}
	// Every gateway write passes a rank gate before it reaches its handler.
	if o.tier == tierGateway && o.method != "get" && !anonymous(o.op) {
		if _, ok := resp["403"]; !ok {
			resp["403"] = map[string]any{
				"description": "FORBIDDEN: the credential lacks the rank this write needs, or a branch rule fences the target.",
				"content":     jsonContent(refBase + envelope),
			}
		}
	}
	if _, ok := resp["default"]; !ok {
		resp["default"] = map[string]any{
			"description": "Unexpected error.",
			"content":     jsonContent(refBase + envelope),
		}
	}
	return nil
}

func jsonContent(ref string) map[string]any {
	return map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": ref}}}
}

// declaredSuccess replaces the generator's default 200 with the success the
// IDL declares: an operation that answers 201 or 202, or redirects, never
// answers 200.
func declaredSuccess(o operation) {
	resp := objOf(o.op["responses"])
	for _, code := range []string{"201", "202", "301", "302", "303", "307", "308"} {
		if _, ok := resp[code]; ok {
			delete(resp, "200")
			return
		}
	}
}

// lowerBody turns a google.api.HttpBody response, which the generator emits
// as content "*/*", into the media type the IDL declares on the operation's
// x-banyan-body extension. An HttpBody response without it is an error: the
// contract must say what the bytes are.
func lowerBody(o operation) error {
	resp := objOf(o.op["responses"])
	ok200 := objOf(resp["200"])
	content := objOf(ok200["content"])
	_, raw := content[anyMedia]
	media, declared := o.op[bodyExt].(string)
	switch {
	case declared && !raw:
		return fmt.Errorf("%s is declared but the success response is not a google.api.HttpBody", bodyExt)
	case declared:
		delete(o.op, bodyExt)
		ok200["content"] = map[string]any{media: map[string]any{"schema": bodySchema(media)}}
		ok200["description"] = o.op["summary"]
	case raw:
		return fmt.Errorf("google.api.HttpBody response without %s", bodyExt)
	}
	return nil
}

// bodySchema is the schema of a raw response body: JSON is free-form, text is
// a string, everything else is binary.
func bodySchema(media string) map[string]any {
	switch {
	case media == "application/json":
		return map[string]any{}
	case strings.HasPrefix(media, "text/"):
		return map[string]any{"type": "string"}
	default:
		return map[string]any{"type": "string", "format": "binary"}
	}
}

// danglingRefs fails when a $ref points at a component that does not exist:
// the error envelopes the rules reference must come from the IDL.
func danglingRefs(paths, schemas map[string]any) error {
	var bad []string
	walk([]any{paths, schemas}, func(m map[string]any) {
		if r, ok := m["$ref"].(string); ok && strings.HasPrefix(r, refBase) {
			if _, exists := schemas[strings.TrimPrefix(r, refBase)]; !exists {
				bad = append(bad, r)
			}
		}
	})
	if len(bad) > 0 {
		return fmt.Errorf("$ref targets missing from the IDL: %s", strings.Join(bad, ", "))
	}
	return nil
}

// lowerInts rewrites the generator's string-typed 64-bit integers to numbers.
func lowerInts(v any) {
	walk(v, func(m map[string]any) {
		f, _ := m["format"].(string)
		if t, _ := m["type"].(string); t == "string" && wideInts[f] {
			m["type"] = "integer"
		}
	})
}

// lowerEnums maps enum members back onto the wire. The IDL names them
// UPPER_SNAKE with the enum name as prefix (MERGE_REQUEST_STATE_OPEN); the
// server answers the bare value in lowercase with hyphens (open,
// merge-request-only).
func lowerEnums(schemas map[string]any) error {
	for _, name := range sortedKeys(schemas) {
		s := objOf(schemas[name])
		values := listOf(s["enum"])
		if len(values) == 0 {
			continue
		}
		prefix := enumPrefix(name)
		out := make([]any, 0, len(values))
		for _, v := range values {
			member, ok := v.(string)
			if !ok || !strings.HasPrefix(member, prefix) {
				return fmt.Errorf("enum %s: member %v lacks the %q prefix the wire mapping needs", name, v, prefix)
			}
			out = append(out, strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(member, prefix)), "_", "-"))
		}
		s["enum"] = out
	}
	return nil
}

// enumPrefix is the UPPER_SNAKE form of an enum name plus the underscore:
// MergeRequestState -> MERGE_REQUEST_STATE_. An acronym run stays one word
// (HTTPVerb -> HTTP_VERB), as in the usual snake-case conventions.
func enumPrefix(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i > 0 && c >= 'A' && c <= 'Z' {
			prev, next := name[i-1], byte(0)
			if i+1 < len(name) {
				next = name[i+1]
			}
			afterLower := (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9')
			if afterLower || (next >= 'a' && next <= 'z') {
				b.WriteByte('_')
			}
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String() + "_"
}

// document fixes the field order of the serialized contract: a reader meets
// the API's identity before its paths. Nested objects keep sorted keys.
type document struct {
	OpenAPI    any            `json:"openapi"`
	Info       any            `json:"info"`
	Tags       any            `json:"tags"`
	Paths      map[string]any `json:"paths"`
	Components map[string]any `json:"components"`
}

func renderJSON(doc map[string]any) ([]byte, error) {
	out, err := json.MarshalIndent(documentFrom(doc), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func documentFrom(doc map[string]any) document {
	tags, _ := doc["tags"].([]any)
	paths, _ := doc["paths"].(map[string]any)
	components, _ := doc["components"].(map[string]any)
	return document{OpenAPI: doc["openapi"], Info: doc["info"], Tags: tags, Paths: paths, Components: components}
}
