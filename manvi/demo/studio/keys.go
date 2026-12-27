package studio

import (
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// keyTable maps every key the binding table names to the event a terminal
// sends for it. It is built from the table itself, so a new binding is
// pressable here the day it is added, and a name no binding uses is unknown.
var keyTable = sync.OnceValue(func() map[string]input.Key {
	table := map[string]input.Key{}
	for _, b := range tui.Bindings() {
		for _, name := range b.Keys {
			if key, ok := decodeKeyName(name); ok {
				table[name] = key
			}
		}
	}
	return table
})

// parseKey resolves a key name spelled as the binding table spells it.
func parseKey(name string) (input.Key, bool) {
	key, ok := keyTable()[name]
	return key, ok
}

// decodeKeyName is the inverse of input.Key.String. The result is checked
// against String before it is accepted, so the two spellings cannot drift.
func decodeKeyName(name string) (input.Key, bool) {
	for t := input.KeyEnter; t <= input.KeyF12; t++ {
		if key := (input.Key{Type: t}); key.String() == name {
			if t == input.KeySpace {
				key.Runes = []rune{' '}
			}
			return key, true
		}
	}
	rest := name
	var mod input.Mod
	for _, m := range []input.Mod{input.ModCtrl, input.ModAlt, input.ModShift, input.ModMeta} {
		// A bare "+" is a key, so a prefix is only a prefix when something
		// follows it.
		if after, found := strings.CutPrefix(rest, m.String()); found && after != "" {
			mod |= m
			rest = after
		}
	}
	key := input.Key{Mod: mod}
	if utf8.RuneCountInString(rest) == 1 {
		key.Runes = []rune(rest)
	} else {
		named, ok := input.Key{}, false
		for t := input.KeyEnter; t <= input.KeyF12 && !ok; t++ {
			named = input.Key{Type: t}
			ok = named.String() == rest
		}
		if !ok {
			return input.Key{}, false
		}
		key.Type = named.Type
	}
	if key.String() != name {
		return input.Key{}, false
	}
	return key, true
}
