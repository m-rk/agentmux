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
// Nothing is ever deleted. A model the config didn't have, with no record
// of whether its provider trains on prompts, is added turned off. The
// result is validated before it is returned.
func Accept(src []byte, rep Report, ids []string) ([]byte, []Proposal, error) {
	chosen, models, err := chooseAll(rep, ids)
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
	if offerings == nil && len(chosen) == 0 {
		offerings = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	} else if offerings == nil {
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
	if err := applyModels(doc.Content[0], models); err != nil {
		return nil, nil, err
	}
	before, err := catalogue.Parse(src)
	if err != nil {
		return nil, nil, err
	}
	off, err := turnOffUnrecorded(doc.Content[0], before, chosen, models)
	if err != nil {
		return nil, nil, err
	}
	for i, p := range chosen {
		if p.Kind == KindAdd {
			prov, name := offeringModelID(*p.Offering)
			chosen[i].TrainingUnknown = off[prov+"/"+name]
		}
	}
	for _, m := range models {
		p := Proposal{ID: m.ID, Kind: m.Kind}
		for _, mc := range m.Models {
			p.TrainingUnknown = p.TrainingUnknown || off[mc.ID()]
		}
		chosen = append(chosen, p)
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
	rep.ModelProposals = dropAccepted(rep.ModelProposals, applied)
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

// chooseAll picks offering proposals and model proposals by id. A model
// batch is "models:<provider>"; a model id (provider/model) picks that
// one model out of its batch, or a retire.
func chooseAll(rep Report, ids []string) ([]Proposal, []ModelProposal, error) {
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("name the proposals to accept, or all")
	}
	if len(ids) == 1 && ids[0] == "all" {
		if len(rep.Proposals) == 0 && len(rep.ModelProposals) == 0 {
			return nil, nil, fmt.Errorf("there are no proposals")
		}
		return rep.Proposals, rep.ModelProposals, nil
	}
	var offerIDs []string
	var models []ModelProposal
	var missing []string
	for _, id := range ids {
		if mp, ok := pickModel(rep.ModelProposals, id); ok {
			models = append(models, mp)
			continue
		}
		if strings.Contains(id, "/") || strings.HasPrefix(id, "models:") {
			missing = append(missing, id)
			continue
		}
		offerIDs = append(offerIDs, id)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, nil, fmt.Errorf("no proposal with id %s", strings.Join(missing, ", "))
	}
	var offers []Proposal
	if len(offerIDs) > 0 {
		var err error
		if offers, err = choose(rep, offerIDs); err != nil {
			return nil, nil, err
		}
	}
	return offers, models, nil
}

// pickModel finds a batch or retire by id, or one model of a batch as a
// batch of one (with the batch's provider entry).
func pickModel(mps []ModelProposal, id string) (ModelProposal, bool) {
	for _, mp := range mps {
		if mp.ID == id {
			return mp, true
		}
	}
	for _, mp := range mps {
		if mp.Kind != KindModels {
			continue
		}
		for _, m := range mp.Models {
			if m.ID() == id {
				one := mp
				one.ID, one.Models = id, []catalogue.ModelConfig{m}
				return one, true
			}
		}
	}
	return ModelProposal{}, false
}

// comesInOff says whether accepting provider/model adds it turned off: cfg
// doesn't have it, neither as a model nor through an offering, and nobody has
// recorded whether its provider trains on prompts. entry is the provider
// entry that comes with it, if any.
func comesInOff(cfg catalogue.Config, entry *catalogue.ProviderConfig, provider, model string) bool {
	if provider == "" || modelConfigured(cfg, provider+"/"+model) {
		return false
	}
	for _, o := range cfg.Offerings {
		if p, m := offeringModelID(o); p == provider && m == model {
			return false
		}
	}
	for _, p := range cfg.Providers {
		if p.ID == provider {
			return p.Trains(model) == nil
		}
	}
	return entry == nil || entry.Trains(model) == nil
}

// turnOffUnrecorded sets enabled: false on each model just added that
// comesInOff, and returns their ids. An added offering names its model but
// has no off setting of its own, so its model gets an entry to hold it.
func turnOffUnrecorded(root *yaml.Node, before catalogue.Config, chosen []Proposal, mps []ModelProposal) (map[string]bool, error) {
	off := map[string]bool{}
	entries := func(key string) *yaml.Node {
		n := mapValue(root, key)
		if n == nil {
			n = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, n)
		}
		n.Style = 0
		return n
	}
	turnOff := func(id string) bool {
		for _, e := range entries("models").Content {
			p, m := mapValue(e, "provider"), mapValue(e, "model")
			if p == nil || m == nil || p.Value+"/"+m.Value != id {
				continue
			}
			if mapValue(e, "enabled") == nil {
				e.Content = append(e.Content,
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "enabled"},
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"})
			}
			off[id] = true
			return true
		}
		return false
	}
	for _, mp := range mps {
		for _, m := range mp.Models {
			if comesInOff(before, mp.ProviderEntry, m.Provider, m.Model) {
				turnOff(m.ID())
			}
		}
	}
	for _, p := range chosen {
		if p.Kind != KindAdd {
			continue
		}
		o := p.Offering
		prov, name := offeringModelID(*o)
		if !comesInOff(before, nil, prov, name) || turnOff(prov+"/"+name) {
			continue
		}
		hosts := o.Hosts
		if len(hosts) == 0 {
			hosts = p.Hosts
		}
		no := false
		var n yaml.Node
		if err := n.Encode(catalogue.ModelConfig{Provider: prov, Model: name, Label: o.Label, Family: o.Family, Version: o.Version,
			Efforts: o.Efforts, Speeds: o.Speeds, Tier: o.Tier, Enabled: &no, Hosts: hosts,
			Runners: []catalogue.ModelRoute{{Runner: o.Runner, Model: o.Model}}}); err != nil {
			return nil, err
		}
		models := entries("models")
		models.Content = append(models.Content, &n)
		off[prov+"/"+name] = true
		// Its own sign-in's plan pays, as it did for the offering alone.
		if (prov == catalogue.UsageClaude || prov == catalogue.UsageChatGPT) && !providerConfigured(before, prov) {
			if err := addProvider(entries("providers"), catalogue.ProviderConfig{ID: prov, Billing: catalogue.BillingSubscription}); err != nil {
				return nil, err
			}
		}
	}
	return off, nil
}

// addProvider adds a provider entry, unless the list has one by that id.
func addProvider(provs *yaml.Node, p catalogue.ProviderConfig) error {
	for _, e := range provs.Content {
		if v := mapValue(e, "id"); v != nil && v.Value == p.ID {
			return nil
		}
	}
	var n yaml.Node
	if err := n.Encode(p); err != nil {
		return err
	}
	provs.Content = append(provs.Content, &n)
	return nil
}

// applyModels adds model batches (their provider entries, new models, and
// new runners of models already there) and marks retired models
// unavailable, in the YAML tree.
func applyModels(root *yaml.Node, mps []ModelProposal) error {
	if len(mps) == 0 {
		return nil
	}
	seq := func(key string) *yaml.Node {
		n := mapValue(root, key)
		if n == nil {
			n = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, n)
		}
		n.Style = 0
		return n
	}
	findModel := func(models *yaml.Node, id string) *yaml.Node {
		for _, e := range models.Content {
			p, m := mapValue(e, "provider"), mapValue(e, "model")
			if p != nil && m != nil && p.Value+"/"+m.Value == id {
				return e
			}
		}
		return nil
	}
	for _, mp := range mps {
		switch mp.Kind {
		case KindModels:
			if mp.ProviderEntry != nil {
				if err := addProvider(seq("providers"), *mp.ProviderEntry); err != nil {
					return err
				}
			}
			models := seq("models")
			for _, m := range mp.Models {
				if e := findModel(models, m.ID()); e != nil {
					runners := mapValue(e, "runners")
					if runners == nil {
						return fmt.Errorf("model %s has no runners list", m.ID())
					}
					for _, r := range m.Runners {
						var n yaml.Node
						if err := n.Encode(r); err != nil {
							return err
						}
						runners.Content = append(runners.Content, &n)
					}
					continue
				}
				var n yaml.Node
				if err := n.Encode(m); err != nil {
					return err
				}
				models.Content = append(models.Content, &n)
			}
		case KindRetireModel:
			e := findModel(seq("models"), mp.ID)
			if e == nil {
				return fmt.Errorf("proposal %s: no such model in the catalogue", mp.ID)
			}
			setMapValue(e, "unavailable", mp.Reason)
		default:
			return fmt.Errorf("proposal %s: unknown kind %q", mp.ID, mp.Kind)
		}
	}
	return nil
}

// dropAccepted removes applied model proposals: whole batches, retires,
// and single models taken out of their batch.
func dropAccepted(mps []ModelProposal, applied []Proposal) []ModelProposal {
	done := map[string]bool{}
	for _, p := range applied {
		done[p.ID] = true
	}
	var out []ModelProposal
	for _, mp := range mps {
		if done[mp.ID] {
			continue
		}
		if mp.Kind == KindModels {
			var left []catalogue.ModelConfig
			for _, m := range mp.Models {
				if !done[m.ID()] {
					left = append(left, m)
				}
			}
			if len(left) == 0 {
				continue
			}
			mp.Models = left
		}
		out = append(out, mp)
	}
	return out
}
