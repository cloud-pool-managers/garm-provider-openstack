// Package schema is the versioned shape of the cloud-boot boot-facts handoff:
// what cloud-boot/init (producer) writes and cloud-boot/guest-init (consumer)
// reads, as an HCL2 document evaluated by package hcl2eval.
//
// v0.1.0 ships two things:
//
//   - the user-data schema guest-init already decodes (Document, Config, Build
//     and the validators in userdata.go): fully typed, behaviour unchanged;
//   - SKELETONS of the cloudboot.* blocks agreed on 2026-12-22 (bootfacts.go):
//     empty, typed placeholders whose shape is NOT decided and which are not
//     decodable yet. Their fields are still to come, tracked by
//     https://github.com/cloud-boot/guest-init/issues/11.
package schema

// SchemaVersion is the version of the schema in this module. It changes with the
// module: a field added or a rule tightened is a new MINOR below v1.
const SchemaVersion = "0.2.0"
