package main

import "runtime/debug"

// version is set at build time with -ldflags "-X main.version=v1.2.3"; empty otherwise.
var version = ""

// versionString is the release version: the ldflags value, else the module version `go install` recorded, else "dev".
func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
