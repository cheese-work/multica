package capability

// L1Entry is one cell of the provider ceiling table.
type L1Entry struct {
	// Controlled is false for providers the stamp does not control.
	Controlled bool
	Allowed    bool
	Default    Value
}

// L1 returns the provider ceiling for a provider and surface.
func L1(p Provider, s Surface) L1Entry { return L1Entry{} }
