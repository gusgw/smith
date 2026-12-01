# Renaming the program

The name is defined once, as `Default` in `internal/name/name.go`. Every other name (commands, services, folders, the group, container names, Matrix device names) is derived from it. A test in `internal/name` fails if the name appears anywhere else, apart from the build files (the Makefile, the Arch package's two files and the Guix package's one), the Go module path in `go.mod` and import lines, and the documentation.

To rename:
1. Change `Default` in `internal/name/name.go`.
2. Change the module path in `go.mod`, and in every import line: `go mod edit -module NEWNAME`, then replace `"OLDNAME/` with `"NEWNAME/` in the `.go` files.
3. Rename the repository on the forge, and update the clone's remote.
4. Replace the old name in the documentation and the README, in the Arch package's `packaging/arch/PKGBUILD` and `packaging/arch/arch.install`, and in the Guix package's `packaging/guix/guix.scm`.
5. Run `make check`.

The key holder takes its name from the environment variable `KEYHOLDER_PROGRAM_NAME`, which the service units set, so its code needs no change.

For a test build under another name without renaming, pass `-ldflags "-X <module>/internal/name.Name=OTHER"` to `go build`.
