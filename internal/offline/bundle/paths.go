package bundle

import (
	"io/fs"
	"path"
	"strings"
)

// SafeArchivePath is shared by the publisher and offline installer.
func SafeArchivePath(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, ":\\\x00\r\n") {
		return false
	}
	lower := strings.ToLower(name)
	base := path.Base(lower)
	if strings.Contains(lower, "dmjdbc") || strings.Contains(lower, "dm.jdbc.driver") || strings.HasPrefix(base, ".env") || strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") || strings.Contains("/"+lower+"/", "/.git/") {
		return false
	}
	switch path.Ext(base) {
	case ".log", ".pem", ".key", ".p12", ".pfx", ".jks", ".sqlite", ".db", ".dmp", ".bak":
		return false
	}
	return true
}

// Permit the conventional metadata directories in web builds while refusing
// arbitrary hidden paths and files, including nested ones.
func SafeDistPath(name string, isDir bool) bool {
	if !SafeArchivePath(name) {
		return false
	}
	parts := strings.Split(name, "/")
	for n, part := range parts {
		if !strings.HasPrefix(part, ".") {
			continue
		}
		if (part != ".vite" && part != ".well-known") || (n == len(parts)-1 && !isDir) {
			return false
		}
	}
	return true
}
