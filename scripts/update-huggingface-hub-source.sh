#!/bin/bash
# Replace internal/hub/testdata/huggingface_hub with the files of one
# huggingface_hub release from PyPI, checked against PyPI's sha256.
# Then run `go test ./internal/hub/`: TestPorted* fail where the library
# changed something this provider ported.
#
# usage: scripts/update-huggingface-hub-source.sh VERSION
set -euo pipefail

if test $# -ne 1; then
	echo "usage: $0 VERSION" >&2
	exit 2
fi
version=$1
dest=$(cd "$(dirname "$0")/.." && pwd)/internal/hub/testdata/huggingface_hub
files=(hf_api.py constants.py utils/_http.py utils/_validators.py)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The wheel's URL and sha256, from PyPI's JSON API.
curl -fsSL "https://pypi.org/pypi/huggingface_hub/$version/json" -o "$work/release.json"
read -r url sha256 < <(python3 -I -c '
import json, sys
for u in json.load(open(sys.argv[1]))["urls"]:
    if u["packagetype"] == "bdist_wheel":
        print(u["url"], u["digests"]["sha256"])
        break
' "$work/release.json")
curl -fsSL "$url" -o "$work/wheel.whl"
echo "$sha256  $work/wheel.whl" | sha256sum -c --quiet

mkdir "$work/x"
python3 -I -m zipfile -e "$work/wheel.whl" "$work/x"
rm -rf "$dest"
mkdir -p "$dest/utils"
for f in "${files[@]}"; do
	cp "$work/x/huggingface_hub/$f" "$dest/$f"
done
cp "$work/x/huggingface_hub-$version.dist-info/licenses/LICENSE" "$dest/LICENSE"
cat > "$dest/SOURCE" <<END
huggingface_hub $version (Apache-2.0), unmodified files from
$url
sha256 $sha256
Refreshed by scripts/update-huggingface-hub-source.sh.
END
echo "huggingface_hub $version -> $dest"
