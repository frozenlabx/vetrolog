//go:build bindings

package main

// Wails compiles and runs the app with the "bindings" tag only to list the
// bound methods for the generated TypeScript; that run must not open or
// migrate the user's data.
const bindingsBuild = true
