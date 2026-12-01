package main

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"

	"go.yaml.in/yaml/v3"
)

// The catalog is a YAML file maintained by the administrator. It is
// configuration, not state. Users can only start what is listed here, with
// the image, volume and limits written here: this is what keeps the
// orchestrator's access to Docker under control.

// App describes one application, which runs as a single container.
type App struct {
	Slug        string `yaml:"-"`
	Name        string `yaml:"name"`
	Description string `yaml:"description"`

	// Who may own an instance: a single user, a group, or both.
	Personal bool `yaml:"personal"`
	Group    bool `yaml:"group"`

	Image    string            `yaml:"image"`
	Command  []string          `yaml:"command"`
	Env      map[string]string `yaml:"env"`
	Port     int               `yaml:"port"`      // where the application listens
	DataPath string            `yaml:"data"`      // directory kept in a volume; empty = none
	MemoryMB int64             `yaml:"memory_mb"` // 0 = unlimited
}

// Catalog is the loaded set of applications.
type Catalog struct {
	apps map[string]App
}

// A slug becomes part of host names and Docker object names, so it must be
// a valid DNS label: lower-case letters, digits and dashes.
var slugPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`)

// LoadCatalog reads and checks the catalog file. reserved lists names that
// the platform itself uses as host names.
func LoadCatalog(path string, reserved ...string) (*Catalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read catalog: %w", err)
	}
	return ParseCatalog(data, reserved...)
}

// ParseCatalog is LoadCatalog without the file access (used by tests).
func ParseCatalog(data []byte, reserved ...string) (*Catalog, error) {
	var file struct {
		Apps map[string]App `yaml:"apps"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse catalog: %w", err)
	}

	c := &Catalog{apps: map[string]App{}}
	var problems []error
	for slug, app := range file.Apps {
		app.Slug = slug
		if err := app.check(reserved); err != nil {
			problems = append(problems, fmt.Errorf("app %q: %w", slug, err))
		}
		c.apps[slug] = app
	}
	// errors.Join returns nil for an empty list, otherwise one error listing
	// every problem, so the administrator sees all mistakes at once.
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	return c, nil
}

func (a App) check(reserved []string) error {
	if !slugPattern.MatchString(a.Slug) {
		return errors.New("name must be 1-24 lower-case letters, digits or dashes")
	}
	for _, r := range reserved {
		if a.Slug == r {
			return errors.New("the name is reserved")
		}
	}
	if !a.Personal && !a.Group {
		return errors.New("enable at least one of: personal, group")
	}
	if a.Image == "" || a.Port < 1 || a.Port > 65535 {
		return errors.New("an image and a valid port are required")
	}
	return nil
}

// App returns the application with this slug.
func (c *Catalog) App(slug string) (App, bool) {
	app, ok := c.apps[slug]
	return app, ok
}

// Apps returns all applications sorted by display name.
func (c *Catalog) Apps() []App {
	apps := make([]App, 0, len(c.apps))
	for _, a := range c.apps {
		apps = append(apps, a)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	return apps
}
