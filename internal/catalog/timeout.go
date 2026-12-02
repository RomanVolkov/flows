package catalog

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

// PluginTimeout retains duration strings in catalog output and pinned snapshots.
type PluginTimeout time.Duration

func (t PluginTimeout) MarshalText() ([]byte, error) {
	return []byte(time.Duration(t).String()), nil
}

func (t *PluginTimeout) UnmarshalText(text []byte) error {
	d, err := time.ParseDuration(string(text))
	if err != nil || d <= 0 {
		return fmt.Errorf("timeout must be a positive duration such as 5m, got %q", text)
	}
	*t = PluginTimeout(d)
	return nil
}

func ParsePluginTimeout(value *yaml.Node) (PluginTimeout, error) {
	if value.ShortTag() != "!!str" {
		return 0, fmt.Errorf("timeout must be a duration string such as 5m")
	}
	var timeout PluginTimeout
	err := timeout.UnmarshalText([]byte(value.Value))
	return timeout, err
}
