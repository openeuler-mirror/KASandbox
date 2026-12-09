package commands

import (
	"regexp"
	"strings"
)

// Parent traversal uses only shell builtins: minimal Android images may not
// provide dirname. Each iteration must shorten the path or fail explicitly.
const createWorkdirScript = `
case "$target" in
    /*) ;;
    *) printf 'WORKDIR: expected an absolute path: %s\n' "$target" >&2; exit 1 ;;
esac

if [ -d "$target" ]; then
    exit 0
fi

first_new=""
check="$target"
while [ ! -d "$check" ]; do
    if [ -e "$check" ] || [ -L "$check" ]; then
        printf 'WORKDIR: path is not a directory: %s\n' "$check" >&2
        exit 1
    fi
    first_new="$check"
    parent=${check%/*}
    [ -n "$parent" ] || parent=/
    if [ "$parent" = "$check" ]; then
        printf 'WORKDIR: cannot find an existing parent directory: %s\n' "$target" >&2
        exit 1
    fi
    check="$parent"
done

if ! mkdir -p -- "$target"; then
    printf 'WORKDIR: failed to create directory: %s\n' "$target" >&2
    exit 1
fi

# Change ownership only under the first new directory, never existing parents.
if ! chown -R -- "$owner" "$first_new"; then
    printf 'WORKDIR: failed to set ownership on: %s\n' "$first_new" >&2
    exit 1
fi
`

func createWorkdirCommand(workdir, username string) string {
	return "target=" + quoteWorkdirPath(workdir) + "\nowner=" + quoteWorkdirArg(username+":"+username) + "\n" + createWorkdirScript
}

func workdirPathCommand(workdir string) string {
	return "cd " + quoteWorkdirPath(workdir) + " && pwd"
}

func quoteWorkdirArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

var workdirEnvReference = regexp.MustCompile(`\\\$|\$(?:[a-zA-Z_][a-zA-Z0-9_]*|\{[a-zA-Z_][a-zA-Z0-9_]*\})`)

// Expand only simple environment references in the guest shell. Quote all other
// text literally, including command substitutions, and keep expanded values in
// double quotes so spaces and shell metacharacters remain part of the path.
// A backslash before a dollar sign requests a literal dollar sign.
func quoteWorkdirPath(value string) string {
	var quoted strings.Builder
	start := 0
	for _, match := range workdirEnvReference.FindAllStringIndex(value, -1) {
		quoted.WriteString(quoteWorkdirArg(value[start:match[0]]))
		reference := value[match[0]:match[1]]
		if reference == `\$` {
			quoted.WriteString(quoteWorkdirArg("$"))
		} else {
			quoted.WriteByte('"')
			quoted.WriteString(reference)
			quoted.WriteByte('"')
		}
		start = match[1]
	}
	quoted.WriteString(quoteWorkdirArg(value[start:]))
	return quoted.String()
}
