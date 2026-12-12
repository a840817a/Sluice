package httpapi

// The names the admin API and the admin UI's JavaScript both spell: Channel
// modes, action names, Export states, reason and failure codes, error codes
// and JSON field names. They are defined in Go and typed again in the UI, so
// this test derives them from the production code and compares them with
// testdata/admin-names.json, which the UI's Node tests read
// (internal/web/admin_test.cjs). A rename on either side then fails a test
// instead of showing up as a raw code on an operator's screen.
//
// Refresh the file, after reading the diff this test prints, with
//
//	go test ./internal/httpapi -run TestAdminNames -update

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/export"
	"github.com/go-chi/chi/v5"
)

var updateNames = flag.Bool("update", false, "rewrite testdata/admin-names.json from the code")

const (
	namesFile    = "testdata/admin-names.json"
	namesRefresh = "go test ./internal/httpapi -run TestAdminNames -update"
)

// namesDoc is the file. Its lists are sorted, and it is written with sorted
// keys, so it does not depend on source order.
type namesDoc struct {
	Modes        []string                     `json:"modes"`
	Actions      []string                     `json:"actions"`
	ExportStates []string                     `json:"export_states"`
	ReasonCodes  []string                     `json:"export_reason_codes"`
	FailureCodes []string                     `json:"export_failure_codes"`
	Errors       []errorName                  `json:"errors"`
	Types        map[string]map[string]string `json:"types"`
	Endpoints    []endpointName               `json:"endpoints"`
}

// errorName is one error code the admin API can answer, with the form field
// it names when it names one, and the packages that produce it.
type errorName struct {
	Code  string   `json:"code"`
	Field string   `json:"field,omitempty"`
	From  []string `json:"from"`
}

// endpointName is one admin API call the UI makes, with the root types of its
// request body and its answer ("" when it has none worth naming).
type endpointName struct {
	Method   string `json:"method"`
	Path     string `json:"path"`
	Request  string `json:"request,omitempty"`
	Response string `json:"response,omitempty"`
}

// adminCalls is every admin API call internal/web/static/admin/js/api.js
// makes, written by hand: the type of the request body and of the answer, as
// the handler decodes and encodes them. Not listed: calls the UI does not
// make (GET .../status, GET /admin/api/exports/{exportID}).
var adminCalls = []struct {
	method, path string
	req, resp    reflect.Type
}{
	{http.MethodGet, "/admin/api/channels", nil, reflect.TypeOf(map[string]ch.ChannelInfo{})},
	{http.MethodGet, "/admin/api/disk", nil, reflect.TypeOf(diskResponse{})},
	{http.MethodPost, "/admin/api/channels", reflect.TypeOf(createRequest{}), reflect.TypeOf(createResponse{})},
	{http.MethodPut, "/admin/api/channels/{channelID}", reflect.TypeOf(ch.Config{}), reflect.TypeOf(updateResponse{})},
	{http.MethodDelete, "/admin/api/channels/{channelID}", nil, nil},
	{http.MethodPost, "/admin/api/channels/{channelID}/restart", nil, reflect.TypeOf(updateResponse{})},
	{http.MethodPost, "/admin/api/channels/{channelID}/stop", nil, reflect.TypeOf(modeResponse{})},
	{http.MethodPost, "/admin/api/channels/{channelID}/transition-to-vod", nil, reflect.TypeOf(modeResponse{})},
	{http.MethodPost, "/admin/api/channels/{channelID}/restore-to-live", nil, reflect.TypeOf(modeResponse{})},
	{http.MethodPost, "/admin/api/channels/{channelID}/keys", reflect.TypeOf(addKeysRequest{}), reflect.TypeOf(keysAddedResponse{})},
	{http.MethodPost, "/admin/api/channels/{channelID}/exports/preflight", reflect.TypeOf(export.Selection{}), reflect.TypeOf(export.Preflight{})},
	{http.MethodPost, "/admin/api/channels/{channelID}/exports", reflect.TypeOf(export.Selection{}), reflect.TypeOf(export.Job{})},
	{http.MethodGet, "/admin/api/exports", nil, reflect.TypeOf([]export.Job{})},
	{http.MethodPost, "/admin/api/exports/{exportID}/cancel", nil, reflect.TypeOf(export.Job{})},
	{http.MethodDelete, "/admin/api/exports/{exportID}", nil, nil},
	// A plain link the browser follows: the body is the file.
	{http.MethodGet, "/admin/api/exports/{exportID}/file", nil, nil},
}

// namesExtraRoots are types the UI reads that no row above has as a root.
var namesExtraRoots = []reflect.Type{reflect.TypeOf(errorBody{})}

func TestAdminNames(t *testing.T) {
	got := deriveNames(t)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	// Through a generic value, so that every object's keys come out sorted.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(generic); err != nil {
		t.Fatal(err)
	}

	if *updateNames {
		if err := os.MkdirAll(filepath.Dir(namesFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(namesFile, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(namesFile)
	if err != nil {
		t.Fatalf("%v\nthe file does not exist yet; create it with\n\t%s", err, namesRefresh)
	}
	if bytes.Equal(want, buf.Bytes()) {
		return
	}
	var wantGeneric any
	if err := json.Unmarshal(want, &wantGeneric); err != nil {
		t.Fatalf("%s is not JSON: %v\nrewrite it with\n\t%s", namesFile, err, namesRefresh)
	}
	onlyFile, onlyCode := diffLines(flatten(wantGeneric), flatten(generic))
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s differs from the names in the code (admin UI tests read it).\n", namesFile)
	writeDiff(&msg, "- only in the file:", onlyFile)
	writeDiff(&msg, "+ only in the code:", onlyCode)
	if len(onlyFile)+len(onlyCode) == 0 {
		msg.WriteString("the values are the same; only the layout differs\n")
	}
	fmt.Fprintf(&msg, "after the admin UI handles the change, refresh the file with\n\t%s", namesRefresh)
	t.Error(msg.String())
}

func deriveNames(t *testing.T) namesDoc {
	t.Helper()
	fset := token.NewFileSet()
	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	chFiles := parseDir(t, fset, "../channel")
	exFiles := parseDir(t, fset, "../export")

	doc := namesDoc{}
	// Modes: the String() of every ChannelMode constant. The values are read
	// from the source and the names from the code, so a constant whose name
	// String() does not give, or a new one, shows up.
	for _, c := range typedConsts(fset, chFiles, "ChannelMode", fail) {
		n, err := strconv.Atoi(c.value)
		if err != nil {
			fail("%s: ChannelMode constant %s is not an integer literal (%q)", c.pos, c.name, c.value)
			continue
		}
		doc.Modes = append(doc.Modes, ch.ChannelMode(n).String())
	}
	for _, c := range typedConsts(fset, chFiles, "Action", fail) {
		doc.Actions = append(doc.Actions, c.value)
	}
	doc.ExportStates = blockValues(fset, exFiles, "StateQueued", fail)
	doc.ReasonCodes = blockValues(fset, exFiles, "CodeNotVOD", fail)
	doc.FailureCodes = blockValues(fset, exFiles, "CodeDiskFull", fail)
	doc.Errors = errorNames(t, fset, fail)

	w := &typeWalker{types: map[string]map[string]string{}, seen: map[string]reflect.Type{}, fail: fail}
	for _, c := range adminCalls {
		row := endpointName{Method: c.method, Path: c.path}
		if c.req != nil {
			row.Request = w.word(c.req)
		}
		if c.resp != nil {
			row.Response = w.word(c.resp)
		}
		doc.Endpoints = append(doc.Endpoints, row)
	}
	for _, r := range namesExtraRoots {
		w.word(r)
	}
	doc.Types = w.types
	checkRoutes(t, fail)

	for _, l := range []*[]string{&doc.Modes, &doc.Actions, &doc.ExportStates, &doc.ReasonCodes, &doc.FailureCodes} {
		sort.Strings(*l)
	}
	sort.Slice(doc.Endpoints, func(i, j int) bool {
		a, b := doc.Endpoints[i], doc.Endpoints[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Method < b.Method
	})
	if len(problems) > 0 {
		sort.Strings(problems)
		t.Fatalf("cannot derive the admin names:\n  %s", strings.Join(problems, "\n  "))
	}
	return doc
}

// checkRoutes fails for a row of adminCalls the router does not serve.
func checkRoutes(t *testing.T, fail func(string, ...any)) {
	t.Helper()
	router := NewRouter(config.Config{}, &Server{}, &AdminServer{}, UI{})
	routes, ok := router.(chi.Routes)
	if !ok {
		fail("NewRouter does not return a chi router")
		return
	}
	served := map[string]bool{}
	err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		served[method+" "+route] = true
		return nil
	})
	if err != nil {
		fail("walking the routes: %v", err)
	}
	for _, c := range adminCalls {
		if !served[c.method+" "+c.path] {
			fail("adminCalls has %s %s, which routes.go does not serve", c.method, c.path)
		}
	}
}

func parseDir(t *testing.T, fset *token.FileSet, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatalf("no Go files in %s", dir)
	}
	return files
}

type constValue struct {
	name, value, pos string
}

// typedConsts lists the constants declared with type typeName, as the source
// text of their values (a string without its quotes).
func typedConsts(fset *token.FileSet, files []*ast.File, typeName string, fail func(string, ...any)) []constValue {
	var out []constValue
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			var curType ast.Expr
			for _, s := range gd.Specs {
				vs := s.(*ast.ValueSpec)
				if vs.Type != nil {
					curType = vs.Type
				} else if len(vs.Values) > 0 {
					curType = nil
				}
				id, ok := curType.(*ast.Ident)
				if !ok || id.Name != typeName {
					continue
				}
				for i, n := range vs.Names {
					pos := fset.Position(n.Pos()).String()
					if len(vs.Values) <= i {
						fail("%s: %s constant %s has an implicit value; give it an explicit literal", pos, typeName, n.Name)
						continue
					}
					v, ok := literal(vs.Values[i])
					if !ok {
						fail("%s: %s constant %s is not a literal", pos, typeName, n.Name)
						continue
					}
					out = append(out, constValue{n.Name, v, pos})
				}
			}
		}
	}
	return out
}

// blockValues lists the string values of the const block that declares marker.
func blockValues(fset *token.FileSet, files []*ast.File, marker string, fail func(string, ...any)) []string {
	var out []string
	found := false
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST || !declares(gd, marker) {
				continue
			}
			found = true
			for _, s := range gd.Specs {
				vs := s.(*ast.ValueSpec)
				for i, n := range vs.Names {
					pos := fset.Position(n.Pos()).String()
					if len(vs.Values) <= i {
						fail("%s: constant %s has no value of its own", pos, n.Name)
						continue
					}
					v, ok := literal(vs.Values[i])
					if !ok {
						fail("%s: constant %s is not a string literal", pos, n.Name)
						continue
					}
					out = append(out, v)
				}
			}
		}
	}
	if !found {
		fail("no const block declares %s", marker)
	}
	return out
}

func declares(gd *ast.GenDecl, name string) bool {
	for _, s := range gd.Specs {
		for _, n := range s.(*ast.ValueSpec).Names {
			if n.Name == name {
				return true
			}
		}
	}
	return false
}

// literal is the value of a basic literal: a string unquoted, a number as
// written.
func literal(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok {
		return "", false
	}
	if bl.Kind == token.STRING {
		s, err := strconv.Unquote(bl.Value)
		return s, err == nil
	}
	return bl.Value, true
}

// errorNames finds every errkind.New and errkind.Field call under internal/
// (tests excluded), and the Code of every errorBody literal in this package.
// A code or field that is not a string literal is a failure, so the list
// cannot be incomplete without anyone seeing it.
func errorNames(t *testing.T, fset *token.FileSet, fail func(string, ...any)) []errorName {
	t.Helper()
	type key struct{ code, field string }
	from := map[key]map[string]bool{}
	add := func(code, field, pkg string) {
		k := key{code, field}
		if from[k] == nil {
			from[k] = map[string]bool{}
		}
		from[k][pkg] = true
	}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		pkg := f.Name.Name
		str := func(e ast.Expr, what string) (string, bool) {
			v, ok := literal(e)
			if !ok {
				fail("%s: %s is not a string literal", fset.Position(e.Pos()), what)
			}
			return v, ok
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "errkind" {
					return true
				}
				switch sel.Sel.Name {
				case "New":
					if len(n.Args) < 2 {
						return true
					}
					if code, ok := str(n.Args[1], "the code of errkind.New"); ok {
						add(code, "", pkg)
					}
				case "Field":
					if len(n.Args) < 3 {
						return true
					}
					code, ok1 := str(n.Args[1], "the code of errkind.Field")
					field, ok2 := str(n.Args[2], "the field of errkind.Field")
					if ok1 && ok2 {
						add(code, field, pkg)
					}
				}
			case *ast.CompositeLit:
				if id, ok := n.Type.(*ast.Ident); ok && id.Name == "errorBody" {
					for _, el := range n.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Code" {
							if code, ok := str(kv.Value, "the Code of an errorBody"); ok {
								add(code, "", pkg)
							}
						}
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var out []errorName
	for k, pkgs := range from {
		e := errorName{Code: k.code, Field: k.field}
		for p := range pkgs {
			e.From = append(e.From, p)
		}
		sort.Strings(e.From)
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Code != out[j].Code {
			return out[i].Code < out[j].Code
		}
		return out[i].Field < out[j].Field
	})
	return out
}

// typeWalker records, for every struct type reachable from the roots it is
// given, its JSON field names and the type word of each.
type typeWalker struct {
	types map[string]map[string]string
	seen  map[string]reflect.Type
	fail  func(string, ...any)
}

var timeType = reflect.TypeOf(time.Time{})

// word is the name of t as a JSON consumer sees it: string, number, bool, a
// struct's name, []T or map[string]T. Structs met on the way are recorded.
func (w *typeWalker) word(t reflect.Type) string {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == timeType {
		return "string"
	}
	switch t.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "bool"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice:
		return "[]" + w.word(t.Elem())
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			w.fail("type %s: a map with a key that is not a string", t)
			return "?"
		}
		return "map[string]" + w.word(t.Elem())
	case reflect.Struct:
		name := t.Name()
		if name == "" {
			w.fail("an anonymous struct %s cannot be named in the file", t)
			return "?"
		}
		if prev, ok := w.seen[name]; ok {
			if prev != t {
				w.fail("two struct types are named %s: %s and %s", name, prev, t)
			}
			return name
		}
		w.seen[name] = t
		fields := map[string]string{}
		w.w(t, fields)
		w.types[name] = fields
		return name
	}
	w.fail("type %s (kind %s) has no word in the file", t, t.Kind())
	return "?"
}

// w adds the JSON fields of struct t to out, flattening embedded structs as
// encoding/json does.
func (w *typeWalker) w(t reflect.Type, out map[string]string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, skip, tagged := jsonName(f)
		if skip {
			continue
		}
		if f.Anonymous && !tagged {
			ft := f.Type
			for ft.Kind() == reflect.Ptr {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				w.w(ft, out)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		out[name] = w.word(f.Type)
	}
}

// jsonName is a field's name in JSON, whether the field is left out, and
// whether its tag named it.
func jsonName(f reflect.StructField) (name string, skip, tagged bool) {
	tag, has := f.Tag.Lookup("json")
	if tag == "-" {
		return "", true, false
	}
	if has {
		if n, _, _ := strings.Cut(tag, ","); n != "" {
			return n, false, true
		}
	}
	return f.Name, false, false
}

// flatten turns a decoded JSON value into one line per leaf, so two values
// can be compared as sets.
func flatten(v any) map[string]bool {
	out := map[string]bool{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				walk(prefix+"."+k, e)
			}
		case []any:
			for _, e := range v {
				b, _ := json.Marshal(e)
				out[prefix+"[] "+string(b)] = true
			}
		default:
			b, _ := json.Marshal(v)
			out[prefix+" = "+string(b)] = true
		}
	}
	walk("", v)
	return out
}

func diffLines(a, b map[string]bool) (onlyA, onlyB []string) {
	for k := range a {
		if !b[k] {
			onlyA = append(onlyA, k)
		}
	}
	for k := range b {
		if !a[k] {
			onlyB = append(onlyB, k)
		}
	}
	sort.Strings(onlyA)
	sort.Strings(onlyB)
	return
}

func writeDiff(b *strings.Builder, head string, lines []string) {
	if len(lines) == 0 {
		return
	}
	const max = 30
	b.WriteString(head + "\n")
	for i, l := range lines {
		if i == max {
			fmt.Fprintf(b, "    ... and %d more\n", len(lines)-max)
			break
		}
		b.WriteString("    " + strings.TrimPrefix(l, ".") + "\n")
	}
}
