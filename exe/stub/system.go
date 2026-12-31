//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func system32Dir() (string, error) {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = os.Getenv("WINDIR")
	}
	if root == "" {
		return "", errors.New("cannot determine Windows system root")
	}
	dir := filepath.Join(root, "System32")
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("System32 directory not found under %q", root)
	}
	return dir, nil
}

func system32Tool(name string) (string, error) {
	dir, err := system32Dir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return "", fmt.Errorf("required system tool %s not found", name)
	}
	return path, nil
}

func powershellTool() (string, error) {
	dir, err := system32Dir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe")
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return "", errors.New("Windows PowerShell not found")
	}
	return path, nil
}
