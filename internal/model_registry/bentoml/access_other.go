//go:build !unix

package bentoml

func writable(string) bool { return true }
