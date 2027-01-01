package schema

// BootFacts is the cloudboot.* namespace: what cloud-boot/init learned about the
// machine and hands to the userland agent. In v0.1.0 every block is a SKELETON:
// an empty, typed placeholder with no `hcl` tags, so no document can set a field
// that is not defined yet. The listed fields are the agreed intent of
// 2026-12-22, not a shape.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type BootFacts struct {
	Net      Net      // cloudboot.net.*
	Host     Host     // cloudboot.host.*
	Locale   Locale   // cloudboot.locale.*
	Keyboard Keyboard // cloudboot.keyboard.*
	Graphics Graphics // cloudboot.graphics.*
	LLDP     LLDP     // cloudboot.lldp.*
	Meta     Meta     // cloudboot.meta.*
}

// Net is cloudboot.net.*: dhcp lease, routes, dns, ntp, mtu.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type Net struct{}

// Host is cloudboot.host.*: hostname, domain, timezone.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type Host struct{}

// Locale is cloudboot.locale.*: locale, language.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type Locale struct{}

// Keyboard is cloudboot.keyboard.*: layout, variant, model.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type Keyboard struct{}

// Graphics is cloudboot.graphics.*: resolution, kms, driver.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type Graphics struct{}

// LLDP is cloudboot.lldp.*: chassis_id, port_id, system_name and the other TLVs.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type LLDP struct{}

// Meta is cloudboot.meta.*: schema_version, source, fetched_at.
//
// TODO: define before v0.2.0, tracked by cloud-boot/guest-init#11.
type Meta struct{}
