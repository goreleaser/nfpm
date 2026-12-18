package msi

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/goreleaser/nfpm/v2"
	"go.digitalxero.dev/go-msi"
)

// The Environment table columns are 255 characters wide; nfpm adds up to three
// prefix characters to the name and "[~];" to the value.
const (
	maxEnvironmentName  = 255 - len("=-*")
	maxEnvironmentValue = 255 - len("[~];")
)

func validateEnvironment(info *nfpm.Info) error {
	set := map[string]bool{}
	entries := map[string]bool{}
	for i, e := range info.MSI.Environment {
		fail := func(reason string) error {
			return fmt.Errorf("package msi.environment[%d]: %s", i, reason)
		}
		mode := strings.ToLower(e.Mode)
		name := strings.ToUpper(e.Name) // Windows variable names ignore case
		switch {
		case e.Name == "":
			return fail("name must be provided")
		case e.Value == "":
			return fail("value must be provided")
		case strings.ContainsAny(e.Name[:1], "+-!*"):
			return fail("name must not start with +, -, ! or *")
		case strings.ContainsAny(e.Name, "=\x00"):
			return fail("name must not contain = or NUL")
		case utf8.RuneCountInString(e.Name) > maxEnvironmentName:
			return fail("name is too long")
		case utf8.RuneCountInString(e.Value) > maxEnvironmentValue:
			return fail("value is too long")
		case strings.Contains(e.Value, "[~]") || strings.Contains(e.Value, "\x00"):
			return fail("value must not contain [~] or NUL; use mode to append or prepend")
		case mode != "" && mode != "set" && mode != "append" && mode != "prepend":
			return fail(fmt.Sprintf("mode %q is not set, append or prepend", e.Mode))
		case (mode == "append" || mode == "prepend") && strings.Contains(e.Value, ";"):
			return fail("value must be a single entry, without ;")
		}
		isSet := mode == "" || mode == "set"
		if previous, seen := set[name]; seen && (previous || isSet) {
			return fail(fmt.Sprintf("conflicts with another entry for %s", e.Name))
		}
		set[name] = isSet
		entry := name + "=" + e.Value
		// property names are case sensitive: only literal values ignore case
		if !strings.Contains(e.Value, "[") {
			entry = strings.ToLower(entry)
		}
		if entries[entry] {
			return fail("duplicates another entry")
		}
		entries[entry] = true
	}
	return nil
}

// addEnvironment attaches the variables to the install location component, so
// that they are written and removed together with the product: it is part of
// every package and, unlike those of files in system folders, never permanent.
func addEnvironment(comp msi.ComponentBuilder, info *nfpm.Info) {
	if len(info.MSI.Environment) == 0 {
		return
	}
	prefix := "=-*" // set on install, remove on uninstall, machine variable
	if info.MSI.PerUser {
		prefix = "=-"
	}
	for _, e := range info.MSI.Environment {
		value := e.Value
		switch strings.ToLower(e.Mode) {
		case "append":
			value = "[~];" + value
		case "prepend":
			value += ";[~]"
		}
		comp.WithEnvironment(prefix+e.Name, value)
	}
}
