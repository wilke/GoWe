package main

import (
	"fmt"
	"os"
	"strings"
)

// secretFlag is a server secret that has a file form (fileFlag, the
// supported one) and a deprecated command-line form (argvFlag). A value on
// the command line is readable by every local process in /proc/<pid>/cmdline.
type secretFlag struct {
	argvFlag string // e.g. "upload-shock-token"
	fileFlag string // e.g. "upload-shock-token-file"
}

// argvDeprecation is the start-up WARN for a secret given on the command
// line. The argv forms are refused from the next release on.
func (f secretFlag) argvDeprecation() string {
	return fmt.Sprintf("--%s on the command line is DEPRECATED and will be refused in the next release: "+
		"the value is readable by every local process in /proc/<pid>/cmdline; "+
		"use --%s <path> (regular file, mode 0600 or stricter)", f.argvFlag, f.fileFlag)
}

// resolve returns the secret from the file flag, or from the deprecated argv
// flag (argvSet: the flag was given, even with an empty value; deprecated is
// then true so the caller logs argvDeprecation). Both forms together are an
// error.
func (f secretFlag) resolve(argvSet bool, argvValue, filePath string) (value string, deprecated bool, err error) {
	if argvSet && filePath != "" {
		return "", false, fmt.Errorf("--%s and --%s are both set; use only --%s", f.argvFlag, f.fileFlag, f.fileFlag)
	}
	if filePath != "" {
		v, err := readSecretFile("--"+f.fileFlag, filePath)
		return v, false, err
	}
	return argvValue, argvSet, nil
}

// readSecretFile reads a secret from path with the checks the worker key file
// gets: a regular file not accessible to group or others (mode 0600 or
// stricter), not empty after trimming surrounding white space.
func readSecretFile(flagName, path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", flagName, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s: %s is not a regular file", flagName, path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("%s: %s has mode %04o; it must be 0600 or stricter (chmod 600 %s)", flagName, path, perm, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: read %s: %w", flagName, path, err)
	}
	v := strings.TrimSpace(string(data))
	if v == "" {
		return "", fmt.Errorf("%s: %s is empty", flagName, path)
	}
	return v, nil
}
