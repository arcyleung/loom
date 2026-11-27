package loom

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

import "gopkg.in/yaml.v3"

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
var dotenvKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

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

// LoadDotEnv loads simple KEY=value entries from path without overwriting
// variables already supplied by the process environment. A missing file is
// allowed so the binary can still be run with ordinary environment variables.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open dotenv file: %w", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !dotenvKeyPattern.MatchString(key) {
			return fmt.Errorf("invalid dotenv entry on line %d", lineNumber)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value, err = strconv.Unquote(value)
			if err != nil {
				return fmt.Errorf("invalid dotenv value on line %d: %w", lineNumber, err)
			}
		} else if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
			value = value[1 : len(value)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("set dotenv variable %q: %w", key, err)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read dotenv file: %w", err)
	}
	return nil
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
