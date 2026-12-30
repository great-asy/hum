package pgcore

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// ReviewParser parses /<repo>/.hum/review.yaml (14.2). v0.2 reads only
// green_checks, which drives that repo's green line (7.10, D44); the other
// sections of 14.2 (rules, reviewers, ...) come later and are ignored here.
// It implements core.ReviewConfigParser.
//
//	green_checks:
//	  - ci:unit                  # a name alone watches the whole repo
//	  - name: ci:docs
//	    watch: [docs/, README.md] # relative to the repo; "/" ends a directory
//
// Watch entries are relative to the repo root like the paths of 14.2 (a
// leading "/" means the same); an entry ending in "/" is a directory
// prefix, any other a single file. Errors are INVALID_ARGUMENT with
// ConfigInvalidDetails, as for merge.yaml.
type ReviewParser struct{}

var _ core.ReviewConfigParser = ReviewParser{}

// Parse validates and compiles the file. repo is the repo prefix ("/kb/").
func (ReviewParser) Parse(repo string, data []byte) (core.ReviewConfig, error) {
	file := repo + core.HumReviewFile
	bad := func(line int, field, reason string) error {
		return withDetails(cerrf(apierr.InvalidArgument, "%s line %d: %s: %s", file, line, field, reason),
			&core.ConfigInvalidDetails{File: file, Line: line, Field: field, Reason: reason})
	}
	var cfg core.ReviewConfig
	if len(strings.TrimSpace(string(data))) == 0 {
		return cfg, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		line := 0
		_, _ = fmt.Sscanf(strings.TrimPrefix(err.Error(), "yaml: "), "line %d", &line)
		return cfg, bad(line, "", "bad_yaml")
	}
	if len(doc.Content) == 0 {
		return cfg, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return cfg, bad(root.Line, "", "not_a_mapping")
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Value != "green_checks" {
			continue
		}
		items, err := seqOf(v, "green_checks", bad)
		if err != nil {
			return cfg, err
		}
		seen := map[string]bool{}
		for j, it := range items {
			field := fmt.Sprintf("green_checks[%d]", j)
			gc, err := parseGreenCheck(repo, it, field, bad)
			if err != nil {
				return cfg, err
			}
			if seen[gc.Name] {
				return cfg, bad(it.Line, field, "bad_value")
			}
			seen[gc.Name] = true
			cfg.GreenChecks = append(cfg.GreenChecks, gc)
		}
	}
	return cfg, nil
}

func parseGreenCheck(repo string, n *yaml.Node, field string, bad badFn) (core.GreenCheck, error) {
	gc := core.GreenCheck{Watch: []string{repo}}
	switch n.Kind {
	case yaml.ScalarNode:
		gc.Name = n.Value
	case yaml.MappingNode:
		var watch *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			switch k.Value {
			case "name":
				if v.Kind != yaml.ScalarNode {
					return gc, bad(v.Line, field+".name", "bad_value")
				}
				gc.Name = v.Value
			case "watch":
				watch = v
			default:
				return gc, bad(k.Line, field+"."+k.Value, "unknown_field")
			}
		}
		if watch != nil {
			ws, err := greenWatch(repo, watch, field+".watch", bad)
			if err != nil {
				return gc, err
			}
			gc.Watch = ws
		}
	default:
		return gc, bad(n.Line, field, "bad_value")
	}
	if gc.Name == "" {
		return gc, bad(n.Line, field+".name", "empty")
	}
	if len(gc.Name) > core.AttestCheckNameMax {
		return gc, bad(n.Line, field+".name", "bad_value")
	}
	return gc, nil
}

func greenWatch(repo string, n *yaml.Node, field string, bad badFn) ([]string, error) {
	var items []*yaml.Node
	switch n.Kind {
	case yaml.ScalarNode:
		items = []*yaml.Node{n}
	case yaml.SequenceNode:
		items = n.Content
	default:
		return nil, bad(n.Line, field, "not_a_list")
	}
	if len(items) == 0 {
		return nil, bad(n.Line, field, "empty")
	}
	var out []string
	for _, it := range items {
		if it.Kind != yaml.ScalarNode || strings.TrimPrefix(it.Value, "/") == "" {
			return nil, bad(it.Line, field, "bad_pattern")
		}
		rel := strings.TrimPrefix(it.Value, "/")
		p, err := normPath(repo+rel, strings.HasSuffix(rel, "/"))
		if err != nil {
			return nil, bad(it.Line, field, "bad_pattern")
		}
		out = append(out, p)
	}
	return out, nil
}
