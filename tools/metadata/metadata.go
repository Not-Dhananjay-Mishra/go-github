// Copyright 2023 The go-github AUTHORS. All rights reserved.
//
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/google/go-github/v89/github"
	"go.yaml.in/yaml/v3"
)

type operation struct {
	Name             string   `yaml:"name,omitempty" json:"name,omitempty"`
	DocumentationURL string   `yaml:"documentation_url,omitempty" json:"documentation_url,omitempty"`
	OpenAPIFiles     []string `yaml:"openapi_files,omitempty" json:"openapi_files,omitempty"`
	Deprecated       bool     `yaml:"deprecated,omitempty" json:"deprecated,omitempty"`
}

type requestBodyInfo struct {
	serviceMethod string
	operationName string
	structs       *ast.StructType
}

func (o *operation) equal(other *operation) bool {
	if o.Name != other.Name || o.DocumentationURL != other.DocumentationURL || o.Deprecated != other.Deprecated {
		return false
	}
	if len(o.OpenAPIFiles) != len(other.OpenAPIFiles) {
		return false
	}
	for i := range o.OpenAPIFiles {
		if o.OpenAPIFiles[i] != other.OpenAPIFiles[i] {
			return false
		}
	}
	return true
}

func (o *operation) clone() *operation {
	return &operation{
		Name:             o.Name,
		DocumentationURL: o.DocumentationURL,
		OpenAPIFiles:     append([]string{}, o.OpenAPIFiles...),
		Deprecated:       o.Deprecated,
	}
}

func operationsEqual(a, b []*operation) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].equal(b[i]) {
			return false
		}
	}
	return true
}

func sortOperations(ops []*operation) {
	slices.SortFunc(ops, func(a, b *operation) int {
		leftVerb, leftURL := parseOpName(a.Name)
		rightVerb, rightURL := parseOpName(b.Name)
		return cmp.Or(cmp.Compare(leftURL, rightURL), cmp.Compare(leftVerb, rightVerb))
	})
}

// normalizeOpPath returns an endpoint with all templated path parameters replaced with *.
func normalizeOpPath(opPath string) string {
	if !strings.ContainsAny(opPath, "{%") {
		return opPath
	}
	segments := strings.Split(opPath, "/")
	for i, segment := range segments {
		if len(segment) == 0 {
			continue
		}
		if segment[0] == '{' || segment[0] == '%' {
			segments[i] = "*"
		}
	}
	return strings.Join(segments, "/")
}

func normalizedOpName(name string) string {
	verb, u := parseOpName(name)
	return strings.TrimSpace(verb + " " + normalizeOpPath(u))
}

// matches something like "GET /some/path".
var opNameRe = regexp.MustCompile(`(?i)(\S+)(?:\s+(\S.*))?`)

func parseOpName(id string) (verb, url string) {
	match := opNameRe.FindStringSubmatch(id)
	if match == nil {
		return "", ""
	}
	u := strings.TrimSpace(match[2])
	if !strings.HasPrefix(u, "/") {
		u = "/" + u
	}
	return strings.ToUpper(match[1]), u
}

type operationsFile struct {
	ManualOps      []*operation               `yaml:"operations,omitempty"`
	OverrideOps    []*operation               `yaml:"operation_overrides,omitempty"`
	GitCommit      string                     `yaml:"openapi_commit,omitempty"`
	OpenapiOps     []*operation               `yaml:"openapi_operations,omitempty"`
	RequestSchemas map[string][]*schemaFields `yaml:"request_schemas,omitempty"`

	// runtime-only fields protected by mu
	mu                  sync.Mutex
	resolvedOps         map[string]*operation
	requestSchemas      map[string]*endpointRequestSchema
	methodBodyParameter map[string]*requestBodyInfo
}

func (m *operationsFile) resolve() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.resolvedOps != nil {
		return
	}
	m.resolvedOps = map[string]*operation{}
	for _, op := range m.OpenapiOps {
		m.resolvedOps[op.Name] = op.clone()
	}
	for _, op := range m.ManualOps {
		m.resolvedOps[op.Name] = op.clone()
	}
	for _, override := range m.OverrideOps {
		_, ok := m.resolvedOps[override.Name]
		if !ok {
			continue
		}
		override = override.clone()
		if override.DocumentationURL != "" {
			m.resolvedOps[override.Name].DocumentationURL = override.DocumentationURL
		}
		if len(override.OpenAPIFiles) > 0 {
			m.resolvedOps[override.Name].OpenAPIFiles = override.OpenAPIFiles
		}
	}
}

func (m *operationsFile) saveFile(filename string) (errOut error) {
	sortOperations(m.ManualOps)
	sortOperations(m.OverrideOps)
	sortOperations(m.OpenapiOps)
	// Create file
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	defer func() {
		e := f.Close()
		if errOut == nil {
			errOut = e
		}
	}()

	// Build a YAML node with deterministic mapping order.
	// We emit keys in the explicit order we want to keep stable across runs.
	doc := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
	}

	// helper to marshal a value into a yaml.Node
	marshalNode := func(v any) (*yaml.Node, error) {
		b, err := yaml.Marshal(v)
		if err != nil {
			return nil, err
		}
		var n yaml.Node
		if err := yaml.Unmarshal(b, &n); err != nil {
			return nil, err
		}
		// Unmarshal puts the value as a DocumentNode with one child.
		if len(n.Content) > 0 {
			return n.Content[0], nil
		}
		return &n, nil
	}

	// order of top-level keys
	topKeys := []struct{
		key string
		val any
	}{
		{"operations", m.ManualOps},
		{"operation_overrides", m.OverrideOps},
		{"openapi_commit", m.GitCommit},
		{"openapi_operations", m.OpenapiOps},
	}

	// append top-level fields in order
	for _, tk := range topKeys {
		k := &yaml.Node{Kind: yaml.ScalarNode, Value: tk.key}
		v, err := marshalNode(tk.val)
		if err != nil {
			return err
		}
		doc.Content = append(doc.Content, k, v)
	}

	// request_schemas: emit mapping with sorted keys for deterministic output
	k := &yaml.Node{Kind: yaml.ScalarNode, Value: "request_schemas"}
	rsNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if m.RequestSchemas != nil {
		var keys []string
		for kk := range m.RequestSchemas {
			keys = append(keys, kk)
		}
		sort.Strings(keys)
		for _, kk := range keys {
			keyNode := &yaml.Node{Kind: yaml.ScalarNode, Value: kk}
			valNode, err := marshalNode(m.RequestSchemas[kk])
			if err != nil {
				return err
			}
			rsNode.Content = append(rsNode.Content, keyNode, valNode)
		}
	}
	doc.Content = append(doc.Content, k, rsNode)

	enc := yaml.NewEncoder(f)
	enc.SetIndent(2)
	defer func() {
		e := enc.Close()
		if errOut == nil {
			errOut = e
		}
	}()
	// Encode the document node
	return enc.Encode(doc)
}

func (m *operationsFile) updateFromGithub(ctx context.Context, client *github.Client, ref string) error {
	commit, resp, err := client.Repositories.GetCommit(ctx, descriptionsOwnerName, descriptionsRepoName, ref, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("unexpected status code: %v", resp.Status)
	}
	ops, err := getOpsFromGithub(ctx, m, client, ref)
	if err != nil {
		return err
	}
	if !operationsEqual(m.OpenapiOps, ops) {
		m.OpenapiOps = ops
		m.GitCommit = commit.GetSHA()
	}
	return nil
}

func loadOperationsFile(filename string) (*operationsFile, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var opsFile operationsFile
	err = yaml.Unmarshal(b, &opsFile)
	if err != nil {
		return nil, err
	}
	return &opsFile, nil
}

func addOperation(ops []*operation, filename, opName, docURL string, deprecated bool) []*operation {
	for _, op := range ops {
		if opName != op.Name {
			continue
		}
		if len(op.OpenAPIFiles) == 0 {
			op.OpenAPIFiles = append(op.OpenAPIFiles, filename)
			op.DocumentationURL = docURL
			op.Deprecated = deprecated
			return ops
		}
		// just append to files, but only add the first ghes file
		if !strings.Contains(filename, "/ghes") {
			op.OpenAPIFiles = append(op.OpenAPIFiles, filename)
			op.Deprecated = op.Deprecated || deprecated
			return ops
		}
		for _, f := range op.OpenAPIFiles {
			if strings.Contains(f, "/ghes") {
				return ops
			}
		}
		op.OpenAPIFiles = append(op.OpenAPIFiles, filename)
		op.Deprecated = op.Deprecated || deprecated
		return ops
	}
	return append(ops, &operation{
		Name:             opName,
		OpenAPIFiles:     []string{filename},
		DocumentationURL: docURL,
		Deprecated:       deprecated,
	})
}

func unusedOps(opsFile *operationsFile, dir string) ([]*operation, error) {
	var usedOps map[string]bool
	err := visitServiceMethods(opsFile, dir, false, func(_ string, fn *ast.FuncDecl, cmap ast.CommentMap) error {
		ops, err := methodOps(opsFile, cmap, fn)
		if err != nil {
			return err
		}
		for _, op := range ops {
			if usedOps == nil {
				usedOps = map[string]bool{}
			}
			usedOps[op.Name] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var result []*operation
	opsFile.resolve()
	for opName, op := range opsFile.resolvedOps {
		if !usedOps[opName] {
			result = append(result, op)
		}
	}
	sortOperations(result)
	return result, nil
}

func updateDocsVisitor(opsFile *operationsFile) nodeVisitor {
	return func(serviceMethod string, fn *ast.FuncDecl, cmap ast.CommentMap) error {
		linksMap := map[string]struct{}{}
		undocMap := map[string]bool{}

		ops, err := methodOps(opsFile, cmap, fn)
		if err != nil {
			return err
		}
		if len(ops) == 0 {
			return fmt.Errorf("no operations defined for %v", serviceMethod)
		}

		for _, op := range ops {
			if op.DocumentationURL == "" {
				undocMap[op.Name] = true
				continue
			}
			linksMap[op.DocumentationURL] = struct{}{}
		}
		undocumentedOps := slices.Sorted(maps.Keys(undocMap))

		// Find the group that comes before the function
		var group *ast.CommentGroup
		for _, g := range cmap[fn] {
			if g.End() == fn.Pos()-1 {
				group = g
			}
		}

		// If there is no group, create one
		if group == nil {
			group = &ast.CommentGroup{
				List: []*ast.Comment{{Text: "//", Slash: fn.Pos() - 1}},
			}
			cmap[fn] = append(cmap[fn], group)
		}

		hasCustomDeprecated := slices.ContainsFunc(group.List, func(comment *ast.Comment) bool {
			return anyDeprecatedRE.MatchString(comment.Text) && !deprecatedRE.MatchString(comment.Text)
		})

		origList := group.List
		group.List = nil
		for _, comment := range origList {
			if metaOpRe.MatchString(comment.Text) ||
				docLineRE.MatchString(comment.Text) ||
				undocRE.MatchString(comment.Text) ||
				deprecatedRE.MatchString(comment.Text) {
				continue
			}
			group.List = append(group.List, comment)
		}

		isDeprecated := slices.ContainsFunc(ops, func(op *operation) bool {
			return op.Deprecated
		})
		if isDeprecated && !hasCustomDeprecated {
			group.List = append(group.List, &ast.Comment{Text: "// Deprecated: This endpoint has been deprecated by GitHub."}, &ast.Comment{Text: "//"})
		}

		// add an empty line before adding doc links
		group.List = append(group.List, &ast.Comment{Text: "//"})

		docLinks := slices.Sorted(maps.Keys(linksMap))
		for i, dl := range docLinks {
			group.List = append(
				group.List,
				&ast.Comment{
					Text: "// GitHub API docs: " + normalizeDocURL(dl),
				},
			)
			if i < len(docLinks)-1 {
				// add empty line between doc links
				group.List = append(group.List, &ast.Comment{Text: "//"})
			}
		}
		_, methodName, _ := strings.Cut(serviceMethod, ".")
		for _, opName := range undocumentedOps {
			line := fmt.Sprintf("// Note: %v uses the undocumented GitHub API endpoint %q.", methodName, opName)
			group.List = append(group.List, &ast.Comment{Text: line})
		}
		for _, op := range ops {
			group.List = append(group.List, &ast.Comment{
				Text: fmt.Sprintf("//meta:operation %v", op.Name),
			})
		}
		group.List[0].Slash = fn.Pos() - 1
		for i := 1; i < len(group.List); i++ {
			group.List[i].Slash = token.NoPos
		}
		return nil
	}
}

// updateDocs updates the code comments in dir with doc urls from metadata.
func updateDocs(opsFile *operationsFile, dir string) error {
	return visitServiceMethods(opsFile, dir, true, updateDocsVisitor(opsFile))
}

type nodeVisitor func(serviceMethod string, fn *ast.FuncDecl, cmap ast.CommentMap) error

// visitServiceMethods runs visit on the ast.Node of every service method in dir. When writeFiles is true it will
// save any changes back to the original file.
func visitServiceMethods(opsFile *operationsFile, dir string, writeFiles bool, visit nodeVisitor) error {
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, dirEntry := range dirEntries {
		filename := filepath.Join(dir, dirEntry.Name())
		if dirEntry.IsDir() ||
			!strings.HasSuffix(filename, ".go") ||
			strings.HasSuffix(filename, "_test.go") {
			continue
		}
		err = errors.Join(err, visitFileMethods(opsFile, writeFiles, filename, visit))
	}
	return err
}

func visitFileMethods(opsFile *operationsFile, updateFile bool, filename string, visit nodeVisitor) error {
	content, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))

	fset := token.NewFileSet()
	fileNode, err := parser.ParseFile(fset, "", content, parser.ParseComments)
	if err != nil {
		return err
	}
	cmap := ast.NewCommentMap(fset, fileNode, fileNode.Comments)

	structs := collectStructs(fileNode)

	var inspectErr error
	ast.Inspect(fileNode, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok {
			return true
		}

		serviceMethod := nodeServiceMethod(fn)
		if serviceMethod == "" {
			return true
		}

		ops, _ := methodOps(opsFile, cmap, fn)

		if st := requestBodyStruct(fn, structs); st != nil && len(ops) > 0 {
			opsFile.mu.Lock()
			if opsFile.methodBodyParameter == nil {
				opsFile.methodBodyParameter = make(map[string]*requestBodyInfo)
			}
			opsFile.methodBodyParameter[serviceMethod] = &requestBodyInfo{
				serviceMethod: serviceMethod,
				operationName: ops[0].Name,
				structs:       st,
			}
			opsFile.mu.Unlock()
		}

		e := visit(serviceMethod, fn, cmap)
		inspectErr = errors.Join(inspectErr, e)
		return true
	})
	if inspectErr != nil {
		return inspectErr
	}
	if !updateFile {
		return nil
	}
	fileNode.Comments = cmap.Filter(fileNode).Comments()
	var buf bytes.Buffer
	err = printer.Fprint(&buf, fset, fileNode)
	if err != nil {
		return err
	}
	updatedContent, err := format.Source(buf.Bytes())
	if err != nil {
		return err
	}
	if bytes.Equal(content, updatedContent) {
		return nil
	}
	return os.WriteFile(filename, updatedContent, 0o600)
}

var (
	metaOpRe        = regexp.MustCompile(`(?i)\s*//\s*meta:operation\s+(\S.+)`)
	undocRE         = regexp.MustCompile(`(?i)\s*//\s*Note:\s+\S.+ uses the undocumented GitHub API endpoint`)
	docLineRE       = regexp.MustCompile(`(?i)\s*//\s*GitHub\s+API\s+docs:`)
	deprecatedRE    = regexp.MustCompile(`(?i)\s*//\s*Deprecated: This endpoint has been deprecated by GitHub\.`)
	anyDeprecatedRE = regexp.MustCompile(`(?i)\s*//\s*Deprecated:`) // Avoid previously tagged Deprecated endpoints
)

// methodOps parses a method's comments for //meta:operation lines and returns the corresponding operations.
func methodOps(opsFile *operationsFile, cmap ast.CommentMap, fn *ast.FuncDecl) ([]*operation, error) {
	var ops []*operation
	var err error
	seen := map[string]bool{}
	for _, g := range cmap[fn] {
		for _, c := range g.List {
			match := metaOpRe.FindStringSubmatch(c.Text)
			if match == nil {
				continue
			}
			opName := strings.TrimSpace(match[1])
			opsFile.resolve()
			var found []*operation
			norm := normalizedOpName(opName)
			for n := range opsFile.resolvedOps {
				if normalizedOpName(n) == norm {
					found = append(found, opsFile.resolvedOps[n])
				}
			}
			switch len(found) {
			case 0:
				err = errors.Join(err, fmt.Errorf("could not find operation %q in openapi_operations.yaml", opName))
			case 1:
				name := found[0].Name
				if seen[name] {
					err = errors.Join(err, fmt.Errorf("duplicate operation: %v", name))
				}
				seen[name] = true
				ops = append(ops, found[0])
			default:
				var foundNames []string
				for _, op := range found {
					foundNames = append(foundNames, op.Name)
				}
				slices.Sort(foundNames)
				err = errors.Join(err, fmt.Errorf("ambiguous operation %q could match any of: %v", opName, foundNames))
			}
		}
	}
	sortOperations(ops)
	return ops, err
}

// metadataDocsAPIVersion is appended to generated docs links.
// Keep this in sync with defaultAPIVersion in github/github.go.
const metadataDocsAPIVersion = "2022-11-28"

// normalizeDocURL cleans docURL's path and enforces metadataDocsAPIVersion for
// https://docs.github.com/rest and
// https://docs.github.com/enterprise-cloud@latest/rest URLs.
func normalizeDocURL(docURL string) string {
	u, err := url.Parse(docURL)
	if err != nil {
		return docURL
	}
	cleanPath := path.Clean(u.Path)
	isRESTDocsURL := u.Host == "docs.github.com" &&
		(cleanPath == "/rest" ||
			strings.HasPrefix(cleanPath, "/rest/") ||
			cleanPath == "/enterprise-cloud@latest/rest" ||
			strings.HasPrefix(cleanPath, "/enterprise-cloud@latest/rest/"))
	if !isRESTDocsURL {
		return docURL
	}

	u.Path = cleanPath
	q := u.Query()
	if q.Get("apiVersion") == "" {
		q.Set("apiVersion", metadataDocsAPIVersion)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// nodeServiceMethod returns the name of the service method represented by fn, or "" if fn is not a service method.
// Name is in the form of "Receiver.Function", for example "IssuesService.Create".
func nodeServiceMethod(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return ""
	}
	recv := fn.Recv.List[0]
	se, ok := recv.Type.(*ast.StarExpr)
	if !ok {
		return ""
	}
	id, ok := se.X.(*ast.Ident)
	if !ok {
		return ""
	}

	// We only want exported methods on exported types where the type name ends in "Service".
	if !id.IsExported() || !fn.Name.IsExported() || !strings.HasSuffix(id.Name, "Service") {
		return ""
	}

	// Skip generated Iterator methods.
	if strings.HasSuffix(fn.Name.Name, "Iter") {
		return ""
	}

	serviceMethod := id.Name + "." + fn.Name.Name
	if skipServiceMethod[serviceMethod] {
		return ""
	}

	return serviceMethod
}

func requestBodyParam(fn *ast.FuncDecl, bodyName string) ast.Expr {
	for _, param := range fn.Type.Params.List {
		for _, name := range param.Names {
			if name.Name == bodyName {
				switch t := param.Type.(type) {
				case *ast.StarExpr:
					return t.X

				case *ast.Ident:
					return t

				case *ast.SelectorExpr:
					return t.Sel
				}
			}
		}
	}

	return nil
}

func requestBodyStruct(fn *ast.FuncDecl, structs map[string]*ast.StructType) *ast.StructType {
	body := requestBodyParam(fn, "body")
	if body == nil {
		return nil
	}
	switch t := body.(type) {
	case *ast.Ident:
		return structs[t.Name]

	case *ast.SelectorExpr:
		return structs[t.Sel.Name]
	}
	return nil
}

func collectStructs(file *ast.File) map[string]*ast.StructType {
	structs := make(map[string]*ast.StructType)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts := spec.(*ast.TypeSpec)

			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}

			structs[ts.Name.Name] = st
		}
	}
	return structs
}

func validateRequestStructs(opsFile *operationsFile, w io.Writer) error {
	totalScanned := 0
	ambiguity := 0
	skipped := 0
	// Copy methodBodyParameter under opsFile.mu to avoid concurrent map access.
	opsFile.mu.Lock()
	mb := make(map[string]*requestBodyInfo, len(opsFile.methodBodyParameter))
	maps.Copy(mb, opsFile.methodBodyParameter)
	opsFile.mu.Unlock()

	for serviceMethod, body := range mb {
		method, path := parseOpName(body.operationName)
		totalScanned++
		schema := getRequestSchema(opsFile, method, path)
		if schema == nil {
			continue
		}

		schemaMap := make(map[string]*schemaFields)
		for _, f := range schema {
			schemaMap[f.Name] = f
		}

		goFields := make(map[string]*ast.Field)
		for _, field := range body.structs.Fields.List {
			if len(field.Names) == 0 {
				continue
			}

			jsonName := field.Names[0].Name
			hasOmitEmpty := false

			if field.Tag != nil {
				tag := reflect.StructTag(strings.Trim(field.Tag.Value, "`"))
				jsonTag := tag.Get("json")

				if jsonTag != "" {
					parts := strings.Split(jsonTag, ",")

					if parts[0] != "" {
						jsonName = parts[0]
					}

					for _, opt := range parts[1:] {
						if opt == "omitempty" {
							hasOmitEmpty = true
						}
					}
				}
			}

			goFields[jsonName] = field

			schemaField, ok := schemaMap[jsonName]
			if !ok {
				ambiguity++
				fmt.Fprintf(w, "%v: extra field %v\n", serviceMethod, jsonName)
				continue
			}

			if !schemaField.Required && !hasOmitEmpty {
				ambiguity++
				fmt.Fprintf(w, "%v: optional field %v should have omitempty\n",
					serviceMethod, jsonName)
			}

			if schemaField.Required && hasOmitEmpty {
				ambiguity++
				fmt.Fprintf(w, "%v: required field %v should not have omitempty\n",
					serviceMethod, jsonName)
			}
		}

		for name := range schemaMap {
			if _, ok := goFields[name]; !ok {
				ambiguity++
				fmt.Fprintf(w, "%v: missing field %v\n", serviceMethod, name)
			}
		}
	}
	fmt.Fprintf(w, "Total scanned: %v, Skipped: %v\n", totalScanned, skipped)
	if ambiguity > 0 {
		return fmt.Errorf("found %v ambiguities", ambiguity)
	}
	return nil
}

// skipServiceMethod lists helper methods that download from URLs returned by
// other endpoints and therefore have no REST API operation of their own.
var skipServiceMethod = map[string]bool{
	"CopilotService.DownloadCopilotMetrics":      true,
	"CopilotService.DownloadDailyMetrics":        true,
	"CopilotService.DownloadPeriodicMetrics":     true,
	"CopilotService.DownloadUserDailyMetrics":    true,
	"CopilotService.DownloadUserPeriodicMetrics": true,
}
