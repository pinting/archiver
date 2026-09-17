package main

import (
	"flag"
	"strings"
)

// permute reorders args so that flags may appear after positional arguments.
//
// Go's flag package stops parsing at the first non-flag argument, which makes
// `arkiv fetch-bundle 3 -o out` silently ignore -o and restore into the
// default directory instead. Moving the positionals to the end first means
// both orderings behave the same way.
//
// A literal "--" ends flag processing: everything after it is positional and
// is left untouched.
func permute(fs *flag.FlagSet, args []string) []string {
	var flags, positional []string

	for i := 0; i < len(args); i++ {
		arg := args[i]

		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			positional = append(positional, arg)
			continue
		}

		flags = append(flags, arg)
		name := strings.TrimLeft(arg, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			// -flag=value carries its own value.
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			// Unknown flag: let Parse produce the error message. Assume it
			// stands alone so the remaining arguments stay in place.
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			// Boolean flags never consume the next argument.
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	if len(positional) == 0 {
		return flags
	}
	// The "--" terminator keeps Parse from re-interpreting a positional that
	// happens to start with a dash.
	return append(append(flags, "--"), positional...)
}
