package nativeui

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	platformDefault int32 = 0
	platformDarwin  int32 = 1
	platformWindows int32 = 2
	platformLinux   int32 = 3
)

var (
	platformMu       sync.Mutex
	platformOverride atomic.Int32
	hostPlatformCode = parsePlatformCode(runtime.GOOS)
)

// Static zero-allocation index shortcut lookup tables (row 0 -> Enter, rows 1..8 -> Mod+2..9).
var (
	darwinIndexShortcuts = [9]string{
		"↵", "⌘2", "⌘3", "⌘4", "⌘5", "⌘6", "⌘7", "⌘8", "⌘9",
	}
	stdIndexShortcuts = [9]string{
		"↵", "Ctrl+2", "Ctrl+3", "Ctrl+4", "Ctrl+5", "Ctrl+6", "Ctrl+7", "Ctrl+8", "Ctrl+9",
	}
)

// Static zero-allocation lookup tables for high-frequency Mod+Key combinations.
var (
	darwinCommonModShortcuts = map[string]string{
		"K": "⌘K", "↵": "⌘↵", "⌫": "⌘⌫", "Z": "⌘Z",
		"C": "⌘C", "V": "⌘V", "X": "⌘X", "A": "⌘A",
		"N": "⌘N", "F": "⌘F", "R": "⌘R", "S": "⌘S",
		"W": "⌘W", "Q": "⌘Q", ",": "⌘,", "/": "⌘/",
		"1": "⌘1", "2": "⌘2", "3": "⌘3", "4": "⌘4",
		"5": "⌘5", "6": "⌘6", "7": "⌘7", "8": "⌘8", "9": "⌘9",
	}
	stdCommonModShortcuts = map[string]string{
		"K": "Ctrl+K", "↵": "Ctrl+↵", "⌫": "Ctrl+⌫", "Z": "Ctrl+Z",
		"C": "Ctrl+C", "V": "Ctrl+V", "X": "Ctrl+X", "A": "Ctrl+A",
		"N": "Ctrl+N", "F": "Ctrl+F", "R": "Ctrl+R", "S": "Ctrl+S",
		"W": "Ctrl+W", "Q": "Ctrl+Q", ",": "Ctrl+,", "/": "Ctrl+/",
		"1": "Ctrl+1", "2": "Ctrl+2", "3": "Ctrl+3", "4": "Ctrl+4",
		"5": "Ctrl+5", "6": "Ctrl+6", "7": "Ctrl+7", "8": "Ctrl+8", "9": "Ctrl+9",
	}
)

func parsePlatformCode(goos string) int32 {
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case "darwin", "macos", "mac":
		return platformDarwin
	case "windows", "win":
		return platformWindows
	default:
		return platformLinux
	}
}

func activePlatformCode() int32 {
	if code := platformOverride.Load(); code != platformDefault {
		return code
	}
	return hostPlatformCode
}

// CurrentPlatform returns the active platform identifier ("darwin", "windows", or "linux").
func CurrentPlatform() string {
	switch activePlatformCode() {
	case platformDarwin:
		return "darwin"
	case platformWindows:
		return "windows"
	default:
		return "linux"
	}
}

// SetPlatformOverride overrides the active platform for cross-OS UI inspection and unit testing.
// Calling the returned restore function reverts to the previous platform state safely.
func SetPlatformOverride(goos string) (restore func()) {
	platformMu.Lock()
	prev := platformOverride.Load()
	trimmed := strings.TrimSpace(goos)
	if trimmed == "" {
		platformOverride.Store(platformDefault)
	} else {
		platformOverride.Store(parsePlatformCode(trimmed))
	}
	platformMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			platformMu.Lock()
			platformOverride.Store(prev)
			platformMu.Unlock()
		})
	}
}

// ModKeySymbol returns the primary command/control key label for the active OS.
func ModKeySymbol() string {
	if activePlatformCode() == platformDarwin {
		return "⌘"
	}
	return "Ctrl+"
}

// AltKeySymbol returns the Option/Alt modifier label for the active OS.
func AltKeySymbol() string {
	if activePlatformCode() == platformDarwin {
		return "⌥"
	}
	return "Alt+"
}

// FormatModShortcut formats a primary modifier + key shortcut (such as "K" -> "⌘K" or "Ctrl+K").
func FormatModShortcut(key string) string {
	isDarwin := activePlatformCode() == platformDarwin
	if len(key) == 1 && key[0] >= 'A' && key[0] <= 'Z' {
		if isDarwin {
			if s, ok := darwinCommonModShortcuts[key]; ok {
				return s
			}
		} else {
			if s, ok := stdCommonModShortcuts[key]; ok {
				return s
			}
		}
	}

	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) == 1 && trimmed[0] >= 'a' && trimmed[0] <= 'z' {
		b := [1]byte{trimmed[0] - ('a' - 'A')}
		trimmed = string(b[:])
	}

	if isDarwin {
		if s, ok := darwinCommonModShortcuts[trimmed]; ok {
			return s
		}
		return "⌘" + trimmed
	}
	if s, ok := stdCommonModShortcuts[trimmed]; ok {
		return s
	}
	return "Ctrl+" + trimmed
}

// FormatIndexShortcut returns the row quick-trigger keycap for 0-based list index idx
// ("↵" for 0, "⌘2".."⌘9" or "Ctrl+2".."Ctrl+9" for 1..8, and "" for >= 9) with zero allocations.
func FormatIndexShortcut(idx int) string {
	if idx < 0 || idx >= 9 {
		return ""
	}
	if activePlatformCode() == platformDarwin {
		return darwinIndexShortcuts[idx]
	}
	return stdIndexShortcuts[idx]
}

// FormatDisplayShortcut formats a configured hotkey string (e.g. "Alt+Space",
// "CmdOrCtrl+Shift+Space") into idiomatic symbols for the active OS.
func FormatDisplayShortcut(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	code := activePlatformCode()
	isDarwin := code == platformDarwin

	tokens := splitShortcutTokens(trimmed)
	if len(tokens) == 0 {
		return ""
	}

	var mods []string
	var mainKey string

	for i, tok := range tokens {
		isLast := i == len(tokens)-1
		lower := strings.ToLower(tok)

		switch lower {
		case "cmdorctrl", "commandorcontrol", "mod", "primary":
			if isDarwin {
				mods = appendUniqueStr(mods, "⌘")
			} else {
				mods = appendUniqueStr(mods, "Ctrl")
			}
		case "cmd", "command", "⌘":
			if isDarwin {
				mods = appendUniqueStr(mods, "⌘")
			} else {
				mods = appendUniqueStr(mods, "Ctrl")
			}
		case "super", "meta", "win":
			switch code {
			case platformDarwin:
				mods = appendUniqueStr(mods, "⌘")
			case platformWindows:
				mods = appendUniqueStr(mods, "Win")
			default:
				mods = appendUniqueStr(mods, "Super")
			}
		case "ctrl", "control", "⌃":
			if isDarwin {
				mods = appendUniqueStr(mods, "⌃")
			} else {
				mods = appendUniqueStr(mods, "Ctrl")
			}
		case "alt", "opt", "option", "⌥":
			if isDarwin {
				mods = appendUniqueStr(mods, "⌥")
			} else {
				mods = appendUniqueStr(mods, "Alt")
			}
		case "shift", "⇧":
			if isDarwin {
				mods = appendUniqueStr(mods, "⇧")
			} else {
				mods = appendUniqueStr(mods, "Shift")
			}
		default:
			if isLast || mainKey == "" {
				mainKey = normalizeKeyDisplayName(tok)
			}
		}
	}

	if isDarwin {
		var sb strings.Builder
		for _, m := range mods {
			sb.WriteString(m)
		}
		sb.WriteString(mainKey)
		return sb.String()
	}

	if mainKey != "" {
		mods = append(mods, mainKey)
	}
	return strings.Join(mods, "+")
}

func splitShortcutTokens(s string) []string {
	var out []string
	rem := s
	for rem != "" {
		idx := strings.IndexByte(rem, '+')
		if idx < 0 {
			tok := strings.TrimSpace(rem)
			if tok != "" {
				out = append(out, tok)
			}
			break
		}
		if idx == 0 {
			// Literal '+' key (e.g. "CmdOrCtrl++").
			out = append(out, "+")
			rem = strings.TrimSpace(rem[1:])
			continue
		}
		part := strings.TrimSpace(rem[:idx])
		if part != "" {
			out = append(out, part)
		}
		after := strings.TrimSpace(rem[idx+1:])
		if after == "" {
			out = append(out, "+")
			break
		}
		rem = after
	}
	return out
}

func normalizeKeyDisplayName(tok string) string {
	trimmed := strings.TrimSpace(tok)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) == 1 {
		if trimmed[0] >= 'a' && trimmed[0] <= 'z' {
			return string(trimmed[0] - ('a' - 'A'))
		}
		return trimmed
	}
	switch strings.ToLower(trimmed) {
	case "space", "spacebar":
		return "Space"
	case "enter", "return":
		return "Enter"
	case "esc", "escape":
		return "Esc"
	case "tab":
		return "Tab"
	case "backspace":
		return "Backspace"
	case "delete", "del":
		return "Delete"
	case "up", "arrowup":
		return "↑"
	case "down", "arrowdown":
		return "↓"
	case "left", "arrowleft":
		return "←"
	case "right", "arrowright":
		return "→"
	default:
		if trimmed[0] >= 'a' && trimmed[0] <= 'z' {
			return strings.ToUpper(trimmed[:1]) + trimmed[1:]
		}
		return trimmed
	}
}

func appendUniqueStr(list []string, val string) []string {
	for _, existing := range list {
		if existing == val {
			return list
		}
	}
	return append(list, val)
}

// RevealInFolderLabel returns the localized system file manager reveal action label.
func RevealInFolderLabel() string {
	switch activePlatformCode() {
	case platformDarwin:
		return "在访达中显示"
	case platformWindows:
		return "在资源管理器中显示"
	default:
		return "在文件管理器中显示"
	}
}

// KeycapMinWidth returns the minimum keycap container width in DIPs so longer
// Windows/Linux modifiers ("Ctrl+2", "Ctrl+K") never overflow or truncate.
func KeycapMinWidth() float32 {
	if activePlatformCode() == platformDarwin {
		return 28
	}
	return 52
}

// ShortcutInputPlaceholder returns a human-friendly global hotkey example for the active OS
// without exposing internal "CmdOrCtrl" framework descriptors.
func ShortcutInputPlaceholder() string {
	if activePlatformCode() == platformDarwin {
		return "例如 Option+Space 或 Cmd+Shift+Space"
	}
	return "例如 Alt+Space 或 Ctrl+Shift+Space"
}
