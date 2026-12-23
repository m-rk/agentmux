package discover

import (
	"bytes"
	"fmt"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
)

// Accept applies the chosen proposals to the catalogue config bytes and
// returns the new bytes and the proposals it applied. ids are proposal
// ids; "all" takes every one. Entries are edited in the YAML tree, so
// comments and hand-written entries stay as they were: an add appends an
// entry, a retire sets its unavailable field, a restore clears it.
// Nothing is ever deleted. The result is validated before it is
// returned.
func Accept(src []byte, rep Report, ids []string) ([]byte, []Proposal, error) {
	chosen, err := choose(rep, ids)
	if err != nil {
		return nil, nil, err
	}
	var doc yaml.Node
	if len(bytes.TrimSpace(src)) == 0 {
		src = []byte("offerings: []\n")
	}
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, nil, fmt.Errorf("catalogue: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("catalogue: not a mapping")
	}
	offerings := mapValue(doc.Content[0], "offerings")
	if offerings == nil {
		offerings = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		doc.Content[0].Content = append(doc.Content[0].Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "offerings"}, offerings)
	}
	offerings.Style = 0 // block style, so a flow-style [] grows readably
	byID := map[string]*yaml.Node{}
	for _, e := range offerings.Content {
		if v := mapValue(e, "id"); v != nil {
			byID[v.Value] = e
		}
	}
	for _, p := range chosen {
		switch p.Kind {
		case KindAdd:
			if byID[p.ID] != nil {
				return nil, nil, fmt.Errorf("proposal %s: the catalogue already has that id", p.ID)
			}
			if p.Offering == nil {
				return nil, nil, fmt.Errorf("proposal %s: no entry to add", p.ID)
			}
			o := *p.Offering
			if len(o.Hosts) == 0 {
				o.Hosts = p.Hosts
			}
			var n yaml.Node
			if err := n.Encode(o); err != nil {
				return nil, nil, err
			}
			offerings.Content = append(offerings.Content, &n)
			byID[p.ID] = &n
		case KindRetire, KindRestore:
			e := byID[p.ID]
			if e == nil {
				return nil, nil, fmt.Errorf("proposal %s: no such entry in the catalogue", p.ID)
			}
			if p.Kind == KindRetire {
				setMapValue(e, "unavailable", p.Reason)
			} else {
				deleteMapKey(e, "unavailable")
			}
		default:
			return nil, nil, fmt.Errorf("proposal %s: unknown kind %q", p.ID, p.Kind)
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, nil, err
	}
	if _, err := catalogue.Parse(buf.Bytes()); err != nil {
		return nil, nil, fmt.Errorf("the accepted catalogue would not load: %w", err)
	}
	return buf.Bytes(), chosen, nil
}

// AcceptFile applies proposals to the catalogue at path, keeping the old
// file beside it as path+".bak", and drops the applied ones from the
// report at reportPath.
func AcceptFile(path, reportPath string, ids []string) ([]Proposal, error) {
	rep, err := LoadReport(reportPath)
	if err != nil {
		return nil, fmt.Errorf("reading proposals: %w", err)
	}
	src, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	out, applied, err := Accept(src, rep, ids)
	if err != nil {
		return nil, err
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
		if err := writeAtomic(path+".bak", src, mode); err != nil {
			return nil, fmt.Errorf("keeping a backup: %w", err)
		}
	}
	if err := writeAtomic(path, out, mode); err != nil {
		return nil, err
	}
	done := map[string]bool{}
	for _, p := range applied {
		done[p.Kind+" "+p.ID] = true
	}
	kept := rep.Proposals[:0]
	for _, p := range rep.Proposals {
		if !done[p.Kind+" "+p.ID] {
			kept = append(kept, p)
		}
	}
	rep.Proposals = kept
	if err := SaveReport(reportPath, rep); err != nil {
		return applied, fmt.Errorf("catalogue updated, but the proposals file was not: %w", err)
	}
	return applied, nil
}

func choose(rep Report, ids []string) ([]Proposal, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("name the proposals to accept, or all")
	}
	if len(ids) == 1 && ids[0] == "all" {
		if len(rep.Proposals) == 0 {
			return nil, fmt.Errorf("there are no proposals")
		}
		return rep.Proposals, nil
	}
	byID := map[string]Proposal{}
	for _, p := range rep.Proposals {
		byID[p.ID] = p
	}
	var out []Proposal
	var missing []string
	for _, id := range ids {
		p, ok := byID[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		out = append(out, p)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("no proposal with id %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setMapValue(m *yaml.Node, key, value string) {
	if v := mapValue(m, key); v != nil {
		v.Kind, v.Tag, v.Value, v.Style = yaml.ScalarNode, "!!str", value, 0
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}

func deleteMapKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}
