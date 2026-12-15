//go:build linux

package supervisor

// RequestHandover asks the supervisor to move to target. Requests while a
// candidate or drainer exists coalesce to the latest target.
func (s *Supervisor) RequestHandover(target Target) error {
	return nil // red seam: accepted but not acted on until slice 7b
}

// SetMaintenance holds (true) or releases (false) the maintenance hold that
// forbids automatic activation.
func (s *Supervisor) SetMaintenance(held bool) {}
