#!/usr/bin/env sh
set -eu

DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
ROOT=$(CDPATH= cd -- "$DIR/.." && pwd)

(cd "$ROOT" && DEBUG_AGENT_WRITE_PAGE_HTML="$DIR/page.html" go test -run '^TestWriteRenderedChatPage$' -count=1 .)
node --test "$DIR/"
