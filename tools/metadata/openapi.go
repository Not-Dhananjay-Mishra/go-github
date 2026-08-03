// Copyright 2023 The go-github AUTHORS. All rights reserved.
//
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/go-github/v89/github"
	"golang.org/x/sync/errgroup"
)

const (
	descriptionsOwnerName = "github"
	descriptionsRepoName  = "rest-api-description"
	descriptionsPath      = "descriptions"
)

type openapiFile struct {
	description  *openapi3.T
	filename     string
	plan         string
	planIdx      int
	releaseMajor int
	releaseMinor int
}

type endpointRequestSchema struct {
	method    string
	path      string
	operation *openapi3.Operation
	fields    []*schemaFields
}

type schemaFields struct {
	Name        string          `yaml:"name"`
	Types       []string        `yaml:"types,omitempty"`
	ItemTypes   []string        `yaml:"item_types,omitempty"`
	Required    bool            `yaml:"required"`
	Description string          `yaml:"description,omitempty"`
	Children    []*schemaFields `yaml:"children,omitempty"`
}

// requestSchemas is stored per-operationsFile in runtime field

// populateRequestSchemas copies requestSchemas into opsFile.RequestSchemas so
// they are persisted alongside the operations in openapi_operations.yaml.
func populateRequestSchemas(opsFile *operationsFile) {
	opsFile.mu.Lock()
	out := make(map[string][]*schemaFields, len(opsFile.requestSchemas))
	for k, v := range opsFile.requestSchemas {
		out[k] = v.fields
	}
	opsFile.mu.Unlock()
	opsFile.RequestSchemas = out
}

func getOpsFromGithub(ctx context.Context, opsFile *operationsFile, client *github.Client, gitRef string) ([]*operation, error) {
	descs, err := getDescriptions(ctx, client, gitRef)
	if err != nil {
		return nil, err
	}
	var ops []*operation
	for _, desc := range descs {
		for p, pathItem := range desc.description.Paths.Map() {
			for method, op := range pathItem.Operations() {
				docURL := ""
				if op.ExternalDocs != nil {
					docURL = op.ExternalDocs.URL
				}
				if op.RequestBody != nil {
					if media, ok := op.RequestBody.Value.Content["application/json"]; ok {
						if media.Schema != nil {
							opsFile.mu.Lock()
							if opsFile.requestSchemas == nil {
								opsFile.requestSchemas = make(map[string]*endpointRequestSchema)
							}
							opsFile.requestSchemas[method+" "+p] = &endpointRequestSchema{
								method:    method,
								path:      p,
								operation: op,
								fields:    getSchemaFields(media.Schema.Value),
							}
							opsFile.mu.Unlock()
						}
					}
				}
				ops = addOperation(ops, desc.filename, method+" "+p, docURL, op.Deprecated)
			}
		}
	}
	deprecateOperations(descs, ops)
	sortOperations(ops)
	return ops, nil
}

func getRequestSchema(opsFile *operationsFile, method, path string) []*schemaFields {
	opsFile.mu.Lock()
	defer opsFile.mu.Unlock()
	if opsFile.requestSchemas == nil {
		return nil
	}
	if schema, ok := opsFile.requestSchemas[method+" "+path]; ok {
		out := make([]*schemaFields, len(schema.fields))
		copy(out, schema.fields)
		return out
	}
	return nil
}

func getSchemaFields(schema *openapi3.Schema) []*schemaFields {
	if schema == nil {
		return nil
	}
	var fields []*schemaFields
	for _, ref := range schema.AllOf {
		if ref != nil && ref.Value != nil {
			fields = append(fields, getSchemaFields(ref.Value)...)
		}
	}
	for _, ref := range schema.OneOf {
		if ref != nil && ref.Value != nil {
			fields = append(fields, getSchemaFields(ref.Value)...)
		}
	}
	for _, ref := range schema.AnyOf {
		if ref != nil && ref.Value != nil {
			fields = append(fields, getSchemaFields(ref.Value)...)
		}
	}
	required := make(map[string]bool)
	for _, r := range schema.Required {
		required[r] = true
	}
	for name, ref := range schema.Properties {
		if ref == nil || ref.Value == nil {
			continue
		}
		prop := ref.Value
		field := &schemaFields{
			Name:        name,
			Required:    required[name],
			Description: prop.Description,
		}
		if prop.Type != nil {
			field.Types = append(field.Types, (*prop.Type)...)
		}
		if slices.Contains(field.Types, "object") {
			field.Children = getSchemaFields(prop)
		}
		if slices.Contains(field.Types, "array") && prop.Items != nil {
			if prop.Items.Value != nil {
				if prop.Items.Value.Type != nil {
					field.ItemTypes = append(field.ItemTypes, (*prop.Items.Value.Type)...)
				}

				if slices.Contains(field.ItemTypes, "object") {
					field.Children = getSchemaFields(prop.Items.Value)
				}
			}
		}

		fields = append(fields, field)
	}
	return fields
}

func deprecateOperations(descs []*openapiFile, ops []*operation) {
	var ghesLatestMajor, ghesLatestMinor int

	for _, desc := range descs {
		if strings.Contains(desc.filename, "/ghes") {
			if desc.releaseMajor > ghesLatestMajor || (desc.releaseMajor == ghesLatestMajor && desc.releaseMinor > ghesLatestMinor) {
				ghesLatestMajor = desc.releaseMajor
				ghesLatestMinor = desc.releaseMinor
			}
		}
	}

	ghesLatest := fmt.Sprintf("/ghes-%v.%v", ghesLatestMajor, ghesLatestMinor)

	for _, op := range ops {
		if op.Deprecated {
			continue
		}

		var latest bool
		for _, f := range op.OpenAPIFiles {
			if strings.Contains(f, "/api.github.com") {
				latest = true
				break
			}
			if strings.Contains(f, "/ghec") {
				latest = true
				break
			}
			if strings.Contains(f, ghesLatest) {
				latest = true
				break
			}
		}

		if !latest {
			op.Deprecated = true
		}
	}
}

func (o *openapiFile) loadDescription(ctx context.Context, client *github.Client, gitRef string) error {
	contents, resp, err := client.Repositories.DownloadContents(
		ctx,
		descriptionsOwnerName,
		descriptionsRepoName,
		o.filename,
		&github.RepositoryContentGetOptions{Ref: gitRef},
	)
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("unexpected status code: %v", resp.Status)
	}
	b, err := io.ReadAll(contents)
	if err != nil {
		return err
	}
	err = contents.Close()
	if err != nil {
		return err
	}
	o.description, err = openapi3.NewLoader().LoadFromData(b)
	return err
}

var dirPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^(?P<plan>api\.github\.com)(-(?P<major>\d+)\.(?P<minor>\d+))?$`),
	regexp.MustCompile(`^(?P<plan>ghec)(-(?P<major>\d+)\.(?P<minor>\d+))?$`),
	regexp.MustCompile(`^(?P<plan>ghes)(-(?P<major>\d+)\.(?P<minor>\d+))?$`),
}

// getDescriptions loads OpenapiFiles for all the OpenAPI 3.0 description files in github/rest-api-description.
// This assumes that all directories in "descriptions/" contain OpenAPI 3.0 description files with the same
// name as the directory (plus the ".json" extension). For example, "descriptions/api.github.com/api.github.com.json".
// Results are sorted by these rules:
//   - Directories that don't match any of the patterns in dirPatterns are removed.
//   - Directories are sorted by the pattern that matched in the same order they appear in dirPatterns.
//   - Directories are then sorted by major and minor version in descending order.
func getDescriptions(ctx context.Context, client *github.Client, gitRef string) ([]*openapiFile, error) {
	_, dir, resp, err := client.Repositories.GetContents(
		ctx,
		descriptionsOwnerName,
		descriptionsRepoName,
		descriptionsPath,
		&github.RepositoryContentGetOptions{Ref: gitRef},
	)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("unexpected status code: %v", resp.Status)
	}
	files := make([]*openapiFile, 0, len(dir))
	for _, d := range dir {
		for i, pattern := range dirPatterns {
			m := pattern.FindStringSubmatch(d.GetName())
			if m == nil {
				continue
			}
			file := openapiFile{
				filename: fmt.Sprintf("descriptions/%v/%v.json", d.GetName(), d.GetName()),
				plan:     m[pattern.SubexpIndex("plan")],
				planIdx:  i,
			}
			rawMajor := m[pattern.SubexpIndex("major")]
			if rawMajor != "" {
				file.releaseMajor, err = strconv.Atoi(rawMajor)
				if err != nil {
					return nil, err
				}
			}
			rawMinor := m[pattern.SubexpIndex("minor")]
			if rawMinor != "" {
				file.releaseMinor, err = strconv.Atoi(rawMinor)
				if err != nil {
					return nil, err
				}
			}
			if file.plan == "ghes" && file.releaseMajor < 3 {
				continue
			}
			files = append(files, &file)
			break
		}
	}
	slices.SortFunc(files, func(a, b *openapiFile) int {
		// sort by the following rules:
		//   - planIdx ascending
		//   - releaseMajor descending
		//   - releaseMinor descending
		return cmp.Or(
			cmp.Compare(a.planIdx, b.planIdx),
			cmp.Compare(b.releaseMajor, a.releaseMajor),
			cmp.Compare(b.releaseMinor, a.releaseMinor),
		)
	})
	g, ctx := errgroup.WithContext(ctx)
	for _, file := range files {
		f := file
		g.Go(func() error {
			return f.loadDescription(ctx, client, gitRef)
		})
	}
	err = g.Wait()
	if err != nil {
		return nil, err
	}
	return files, nil
}

// loadRequestSchemas populates the in-memory requestSchemas map from the
// request_schemas section stored inside openapi_operations.yaml.
func loadRequestSchemas(opsFile *operationsFile) {
	opsFile.mu.Lock()
	opsFile.requestSchemas = make(map[string]*endpointRequestSchema, len(opsFile.RequestSchemas))
	for k, fields := range opsFile.RequestSchemas {
		opsFile.requestSchemas[k] = &endpointRequestSchema{
			fields: fields,
		}
	}
	opsFile.mu.Unlock()
}
