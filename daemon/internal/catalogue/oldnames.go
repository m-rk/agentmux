package catalogue

import (
	"encoding/json"
	"fmt"

	"gopkg.in/yaml.v3"
)

// "usage" was called "fuel". Every reader here takes either name, so a
// catalogue file or a saved report from before still loads. The JSON
// carries both names with the same value, for programs that still read
// the old one. What agentmux writes to the config file is "usage" alone.
//
// The types below exist only to encode and decode: a plain copy has the
// fields and tags of the original without its methods.

type (
	plainOffering       Offering
	plainProviderConfig ProviderConfig
	plainProviderInfo   ProviderInfo
	plainModel          Model
	plainConfig         Config
	plainCatalogue      Catalogue
)

// eitherName is the value given under "usage" or, failing that, "fuel".
// In config, giving both with different values is an error: a silent pick
// would leave one of the two lines looking as if it counted.
func eitherName(who, usage, old string) (string, error) {
	if usage != "" && old != "" && usage != old {
		return "", fmt.Errorf("%s: usage is %q but fuel, its old name, is %q; keep one", who, usage, old)
	}
	if usage == "" {
		return old, nil
	}
	return usage, nil
}

func (o *Offering) UnmarshalYAML(n *yaml.Node) error {
	var v struct {
		plainOffering `yaml:",inline"`
		Fuel          string `yaml:"fuel"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	u, err := eitherName(fmt.Sprintf("offering %q", v.ID), v.Usage, v.Fuel)
	if err != nil {
		return err
	}
	*o = Offering(v.plainOffering)
	o.Usage = u
	return nil
}

func (p *ProviderConfig) UnmarshalYAML(n *yaml.Node) error {
	var v struct {
		plainProviderConfig `yaml:",inline"`
		Fuel                string `yaml:"fuel"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	u, err := eitherName(fmt.Sprintf("provider %q", v.ID), v.Usage, v.Fuel)
	if err != nil {
		return err
	}
	*p = ProviderConfig(v.plainProviderConfig)
	p.Usage = u
	return nil
}

func (c *Config) UnmarshalYAML(n *yaml.Node) error {
	var v struct {
		plainConfig `yaml:",inline"`
		Fuel        []UsagePool `yaml:"fuel"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	if len(v.Usage) > 0 && len(v.Fuel) > 0 {
		return fmt.Errorf("the file has both a usage list and a fuel list, its old name; keep one")
	}
	*c = Config(v.plainConfig)
	if len(c.Usage) == 0 {
		c.Usage = v.Fuel
	}
	return nil
}

func (o Offering) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		plainOffering
		Fuel string `json:"fuel"`
	}{plainOffering(o), o.Usage})
}

func (o *Offering) UnmarshalJSON(b []byte) error {
	var v struct {
		plainOffering
		Fuel string `json:"fuel"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*o = Offering(v.plainOffering)
	if o.Usage == "" {
		o.Usage = v.Fuel
	}
	return nil
}

func (p ProviderConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		plainProviderConfig
		Fuel string `json:"fuel,omitempty"`
	}{plainProviderConfig(p), p.Usage})
}

func (p *ProviderConfig) UnmarshalJSON(b []byte) error {
	var v struct {
		plainProviderConfig
		Fuel string `json:"fuel"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*p = ProviderConfig(v.plainProviderConfig)
	if p.Usage == "" {
		p.Usage = v.Fuel
	}
	return nil
}

func (p ProviderInfo) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		plainProviderInfo
		Fuel string `json:"fuel"`
	}{plainProviderInfo(p), p.Usage})
}

func (m Model) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		plainModel
		Fuel string `json:"fuel"`
	}{plainModel(m), m.Usage})
}

func (c Catalogue) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		plainCatalogue
		Fuel []UsagePool `json:"fuel,omitempty"`
	}{plainCatalogue(c), c.Usage})
}
