// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"bytes"

	"go.yaml.in/yaml/v2"
	yamlv3 "go.yaml.in/yaml/v3"
)

// UnmarshalStrict unmarshals YAML input strictly into out, expanding YAML merge
// keys (<<:) so merged mappings can override keys from anchored mappings
// without triggering yaml/v2 duplicate-key errors.
func UnmarshalStrict(in []byte, out any) error {
	resolved, ok := resolveYAMLMergeKeys(in)
	if !ok {
		return yaml.UnmarshalStrict(in, out)
	}
	return yaml.UnmarshalStrict(resolved, out)
}

func resolveYAMLMergeKeys(in []byte) ([]byte, bool) {
	if !bytes.Contains(in, []byte("<<")) {
		return nil, false
	}

	var doc yamlv3.Node
	if err := yamlv3.Unmarshal(in, &doc); err != nil {
		return nil, false
	}

	active := make(map[*yamlv3.Node]bool)
	changed, valid := expandMergeNodes(&doc, active)
	if !valid || !changed {
		return nil, false
	}

	out, err := yamlv3.Marshal(&doc)
	if err != nil {
		return nil, false
	}
	return out, true
}

func expandMergeNodes(node *yamlv3.Node, active map[*yamlv3.Node]bool) (changed, valid bool) {
	if node == nil || active[node] {
		return false, true
	}
	active[node] = true
	defer delete(active, node)

	valid = true
	switch node.Kind {
	case yamlv3.DocumentNode, yamlv3.SequenceNode:
		for _, child := range node.Content {
			c, v := expandMergeNodes(child, active)
			if !v {
				return false, false
			}
			if c {
				changed = true
			}
		}
		return changed, true
	case yamlv3.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			c1, v1 := expandMergeNodes(node.Content[i], active)
			c2, v2 := expandMergeNodes(node.Content[i+1], active)
			if !v1 || !v2 {
				return false, false
			}
			if c1 || c2 {
				changed = true
			}
		}

		merged, applied, ok := mergeMappingNode(node, active)
		if !ok {
			return false, false
		}
		if applied {
			node.Content = merged
			changed = true
		}
		return changed, true
	case yamlv3.AliasNode:
		if node.Alias != nil {
			return expandMergeNodes(node.Alias, active)
		}
		return false, true
	default:
		return false, true
	}
}

func mergeMappingNode(node *yamlv3.Node, active map[*yamlv3.Node]bool) (merged []*yamlv3.Node, applied, ok bool) {
	hasMerge := false
	for i := 0; i+1 < len(node.Content); i += 2 {
		if isMergeKey(node.Content[i]) {
			hasMerge = true
			break
		}
	}
	if !hasMerge {
		return nil, false, true
	}

	seen := make(map[string]bool)
	var mergeSources []*mappingSource

	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if isMergeKey(k) {
			srcs, valid := collectMergeMappings(v, active)
			if !valid {
				return nil, false, false
			}
			mergeSources = append(mergeSources, srcs...)
			continue
		}
		if k.Kind == yamlv3.ScalarNode {
			seen[k.Value] = true
		}
		merged = append(merged, k, v)
	}

	for _, src := range mergeSources {
		for i := 0; i+1 < len(src.node.Content); i += 2 {
			k, v := src.node.Content[i], src.node.Content[i+1]
			if k.Kind == yamlv3.ScalarNode {
				if seen[k.Value] {
					continue
				}
				seen[k.Value] = true
			}
			merged = append(merged, cloneYAMLNode(k, active), cloneYAMLNode(v, active))
		}
	}

	return merged, true, true
}

type mappingSource struct {
	node *yamlv3.Node
}

func collectMergeMappings(v *yamlv3.Node, active map[*yamlv3.Node]bool) ([]*mappingSource, bool) {
	if v == nil {
		return nil, false
	}
	if v.Kind == yamlv3.AliasNode {
		v = v.Alias
	}
	if v == nil {
		return nil, false
	}

	switch v.Kind {
	case yamlv3.MappingNode:
		if _, valid := expandMergeNodes(v, active); !valid {
			return nil, false
		}
		return []*mappingSource{{node: v}}, true
	case yamlv3.SequenceNode:
		var out []*mappingSource
		for _, item := range v.Content {
			target := item
			if target.Kind == yamlv3.AliasNode {
				target = target.Alias
			}
			if target == nil || target.Kind != yamlv3.MappingNode {
				return nil, false
			}
			if _, valid := expandMergeNodes(target, active); !valid {
				return nil, false
			}
			out = append(out, &mappingSource{node: target})
		}
		return out, true
	default:
		return nil, false
	}
}

func isMergeKey(k *yamlv3.Node) bool {
	return k != nil && k.Kind == yamlv3.ScalarNode && (k.Tag == "!!merge" || k.Value == "<<")
}

func cloneYAMLNode(n *yamlv3.Node, active map[*yamlv3.Node]bool) *yamlv3.Node {
	if n == nil {
		return nil
	}
	if n.Kind == yamlv3.AliasNode && n.Alias != nil {
		if active[n.Alias] {
			cp := *n
			cp.Anchor = ""
			return &cp
		}
		active[n.Alias] = true
		defer delete(active, n.Alias)
		return cloneYAMLNode(n.Alias, active)
	}
	cp := *n
	cp.Anchor = ""
	if len(n.Content) > 0 {
		cp.Content = make([]*yamlv3.Node, len(n.Content))
		for i, c := range n.Content {
			cp.Content[i] = cloneYAMLNode(c, active)
		}
	}
	return &cp
}
