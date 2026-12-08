package commands

import "strings"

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
	return "target=" + quoteWorkdirArg(workdir) + "\nowner=" + quoteWorkdirArg(username+":"+username) + "\n" + createWorkdirScript
}

func workdirPathCommand(workdir string) string {
	return "cd " + quoteWorkdirArg(workdir) + " && pwd"
}

func quoteWorkdirArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
