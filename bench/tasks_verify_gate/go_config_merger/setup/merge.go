package cfgmerge

// Merge combines base, overlay, and env layers into one configuration map.
func Merge(base, overlay, env map[string]string) map[string]string {
	// Bug: mutates base directly and lets blank overrides clobber non-empty values.
	out := base
	if out == nil {
		out = map[string]string{}
	}
	for k, v := range overlay {
		out[k] = v
	}
	for k, v := range env {
		out[k] = v
	}
	return out
}
