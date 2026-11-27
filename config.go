package loom

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
)

import "gopkg.in/yaml.v3"

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

type Config struct {
	Sites []Site `yaml:"sites"`
}

type Site struct {
	ID             string `yaml:"id"`
	Name           string `yaml:"name"`
	Host           string `yaml:"host"`
	User           string `yaml:"user"`
	Port           int    `yaml:"port"`
	IdentityFile   string `yaml:"identity_file,omitempty"`
	KnownHostsFile string `yaml:"known_hosts_file,omitempty"`
}

func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if len(c.Sites) == 0 {
		return fmt.Errorf("config sites must contain at least one entry")
	}
	seen := make(map[string]struct{}, len(c.Sites))
	for i := range c.Sites {
		s := &c.Sites[i]
		if !idPattern.MatchString(s.ID) {
			return fmt.Errorf("sites[%d].id must match %s", i, idPattern.String())
		}
		if _, ok := seen[s.ID]; ok {
			return fmt.Errorf("duplicate site id %q", s.ID)
		}
		seen[s.ID] = struct{}{}
		if s.Name == "" {
			s.Name = s.ID
		}
		if s.Host == "" || s.User == "" {
			return fmt.Errorf("sites[%d] requires host and user", i)
		}
		if s.Port == 0 {
			s.Port = 22
		}
		if s.Port < 1 || s.Port > 65535 {
			return fmt.Errorf("sites[%d].port must be between 1 and 65535", i)
		}
	}
	return nil
}

func (s Site) Address() string { return fmt.Sprintf("%s@%s", s.User, s.Host) }
