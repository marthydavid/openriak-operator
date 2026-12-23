#!/bin/bash
# Mirrors every repository of pins.txt locally with the listed branch moved to the pinned commit,
# and makes git use the mirror for that repository's GitHub URL. A build that clones "branch X"
# then always gets the reviewed commit, whatever upstream pushed since.
set -euo pipefail
pins="$1" mirrors="${2:-/mirrors}"
mkdir -p "$mirrors"

while read -r repo branch commit; do
    [[ -z "$repo" || "$repo" == \#* ]] && continue
    dir="$mirrors/$repo.git"
    [[ -d "$dir" ]] || git clone --quiet --bare "https://github.com/$repo.git" "$dir"
    git -C "$dir" cat-file -e "$commit^{commit}"
    git -C "$dir" update-ref "refs/heads/$branch" "$commit"
    echo "pinned $repo $branch -> $commit"
done < "$pins"

# Only now redirect the URLs. insteadOf matches prefixes and the longest one wins, so a rule for
# leveldb would capture leveldb_ee until that has a rule of its own.
for dir in "$mirrors"/*/*.git; do
    repo="${dir#"$mirrors"/}"
    git config --global --add "url.file://$dir.insteadOf" "https://github.com/$repo"
    git config --global --add "url.file://$dir.insteadOf" "https://github.com/${repo%.git}"
done
