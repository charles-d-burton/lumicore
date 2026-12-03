package devices

// BuiltinDrivers is populated by cmd/lumicore (or tests) to avoid import cycles
// between internal/devices and internal/devices/<model> implementations.
// See CONTRIBUTING.md for the 3-step PR checklist to add a new Aqara product driver.
func NewDefaultRegistry(drivers ...Driver) (*Registry, error) {
	reg := NewRegistry()
	for _, d := range drivers {
		if err := reg.Register(d); err != nil {
			return nil, err
		}
	}
	return reg, nil
}
