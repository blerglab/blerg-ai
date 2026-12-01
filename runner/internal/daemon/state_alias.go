package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
)

var stateAliasName = regexp.MustCompile(`^\.blerg-runner-daemon-[0-9a-f]{32}$`)

func resolveDefaultStateAlias(home string) (string, error) {
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(realHome)
	if err != nil || !info.IsDir() || !ownedByDaemon(info) {
		return "", fmt.Errorf("invalid daemon home directory")
	}
	alias := filepath.Join(realHome, ".blerg-runner-daemon")
	info, err = os.Lstat(alias)
	if os.IsNotExist(err) {
		return "", fmt.Errorf("daemon state is missing; run the desktop installer")
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if !info.IsDir() {
			return "", fmt.Errorf("daemon state is not a directory")
		}
		return alias, nil
	}
	if !ownedByDaemon(info) {
		return "", fmt.Errorf("daemon state link belongs to another user")
	}
	name, err := os.Readlink(alias)
	if err != nil {
		return "", err
	}
	if !stateAliasName.MatchString(name) {
		return "", fmt.Errorf("unrecognized daemon state link")
	}
	target := filepath.Join(realHome, name)
	info, err = os.Lstat(target)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !ownedByDaemon(info) || info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("invalid daemon state link target")
	}
	return target, nil
}

// PinDesktopStateDir fixes the macOS default for this process and its host children.
func PinDesktopStateDir() error {
	return pinDesktopStateDirForOS(runtime.GOOS)
}

func pinDesktopStateDirForOS(goos string) error {
	if goos != "darwin" || os.Getenv(DaemonStateDirEnv) != "" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	state, err := resolveDefaultStateAlias(home)
	if err != nil {
		return err
	}
	return os.Setenv(DaemonStateDirEnv, state)
}

func agentSkillStateDir(configuredHome, processHome, state string, pod bool, goos string) string {
	if pod {
		if configuredHome == "" {
			configuredHome = processHome
		}
		return PodSkillStateDir(configuredHome)
	}
	if configuredHome != "" {
		if goos == "darwin" && filepath.Clean(configuredHome) == filepath.Clean(processHome) {
			return state
		}
		return filepath.Join(configuredHome, ".blerg-runner-daemon")
	}
	return state
}
