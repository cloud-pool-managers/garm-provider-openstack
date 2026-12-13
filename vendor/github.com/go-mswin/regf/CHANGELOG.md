# Changelog

## v0.2.0

Behaviour changes, hence a minor version.

- `SetString` refuses a hive whose base block flags (offset 144) have bit
  0x1 set, a kernel transaction lock, with the new `ErrLocked`; nothing is
  written.
- Key and value names match by upper-case UTF-16 code unit, as Windows does,
  not by `strings.EqualFold` (the Kelvin sign no longer matches `k`).
- A cell at an offset that is not a multiple of 8, or whose size is not a
  multiple of 8, is corrupt.
- Documented: an interrupted edit leaves the hive dirty and stale
  `.LOG1`/`.LOG2` files may then be replayed.
- Fuzz seeds for repeated lists, big data and nested `ri` lists.

## v0.1.0

First release.

- `Open` validates the base block (signature, checksum, major 1, minor 3 to 6,
  hive bins size) and walks every hbin header under bounds.
- Read: `Hive.Key` (case-insensitive, `\`-separated), `Key.Subkeys`,
  `Key.Values`, `Key.Value`, `Value.String` for REG_SZ and REG_EXPAND_SZ;
  nk, vk, li, lf, lh, ri and db cells; cycle-guarded subkey lists.
- `Hive.CurrentControlSet` resolves `Select\Current` to `ControlSetNNN`.
- Edit: `Hive.SetString` rewrites an existing string value in place (the
  existing data cell, or inline data of 4 bytes or fewer). It never allocates
  and never grows the file: a value that does not fit returns `ErrNoRoom` and
  writes nothing. It refuses a dirty hive (`ErrDirty`), bumps the primary
  sequence, writes, sets the secondary sequence equal and recomputes the
  checksum.
- Builds and tests on every GOOS.
