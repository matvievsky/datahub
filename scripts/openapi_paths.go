//go:build ignore

// Write a corrected OpenAPI document to stdout after apispec's :param conversion.
package main

import (
	"fmt"
	"log"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: go run scripts/openapi_paths.go generated.yaml")
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		log.Fatal(err)
	}
	if len(doc.Content) == 0 {
		log.Fatal("empty OpenAPI document")
	}
	paths := field(doc.Content[0], "paths")
	if paths == nil {
		log.Fatal("generated OpenAPI document has no paths")
	}
	for _, path := range []string{
		"/versions/{versionID}/records:bulk",
		"/versions/{versionID}/embeddings:bulk",
		"/versions/{versionID}:publish",
	} {
		if err := restoreAction(paths, path); err != nil {
			log.Fatal(err)
		}
	}
	enc := yaml.NewEncoder(os.Stdout)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		log.Fatal(err)
	}
}

func restoreAction(paths *yaml.Node, path string) error {
	prefix, verb, _ := strings.Cut(path, ":")
	generated := prefix + "{" + verb + "}"
	for i := 0; i < len(paths.Content); i += 2 {
		key, item := paths.Content[i], paths.Content[i+1]
		if key.Value != generated && key.Value != path {
			continue
		}
		key.Value = path
		op := field(item, "post")
		if op == nil {
			break
		}
		if params := field(op, "parameters"); params != nil {
			params.Content = slices.DeleteFunc(params.Content, func(p *yaml.Node) bool {
				in, name := field(p, "in"), field(p, "name")
				return in != nil && in.Value == "path" && name != nil && name.Value == verb
			})
		}
		return nil
	}
	return fmt.Errorf("generated OpenAPI document is missing POST %s", path)
}

func field(mapping *yaml.Node, name string) *yaml.Node {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == name {
			return mapping.Content[i+1]
		}
	}
	return nil
}
