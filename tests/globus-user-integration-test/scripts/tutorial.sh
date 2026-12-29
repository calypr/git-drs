#!/usr/bin/env bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "$SCRIPT_DIR/common.sh"
load_env
export TUTORIAL_SYFON_ENDPOINT="${TUTORIAL_SYFON_ENDPOINT:-http://localhost:8080}"
export TUTORIAL_SYFON_SCOPE="${TUTORIAL_SYFON_SCOPE:-example/tutorial}"
export TUTORIAL_SYFON_BUCKET="${TUTORIAL_SYFON_BUCKET:-local-bucket}"
export TUTORIAL_SYFON_STORAGE_PREFIX="${TUTORIAL_SYFON_STORAGE_PREFIX:-tmp}"
export TUTORIAL_SYFON_USERNAME="${TUTORIAL_SYFON_USERNAME:-drs-user}"
export TUTORIAL_SYFON_PASSWORD="${TUTORIAL_SYFON_PASSWORD:-drs-pass}"
require_tools
require_vars TEST_REMOTE WORK_ROOT GLOBUS_DESTINATION_ROOT_PATH TUTORIAL_GLOBUS_REFERENCES \
  GIT_DRS_GLOBUS_DESTINATION_COLLECTION TUTORIAL_SYFON_ENDPOINT \
  TUTORIAL_SYFON_SCOPE TUTORIAL_SYFON_STORAGE_PREFIX

test_bin_dir="$(mktemp -d)"
trap 'rm -rf "$test_bin_dir"' EXIT
(
  cd "$REPO_ROOT"
  go build -o "$test_bin_dir/git-drs" .
)
export PATH="$test_bin_dir:$PATH"
print_git_drs_version

# The fixture has three already registered Globus objects with known checksums.
references="$test_bin_dir/references.tsv"
cp "$TUTORIAL_GLOBUS_REFERENCES" "$references"
if ! awk -F '\t' '
  NR == 1 { if ($0 != "drs_uri\tpath\tsha256") exit 1; next }
  NF != 3 || $1 !~ /^drs:\/\// || $2 !~ /^tutorial\/file[123]\.txt$/ ||
    length($3) != 64 || $3 !~ /^[a-f0-9]+$/ || seen[$2]++ { exit 1 }
  END { if (NR != 4) exit 1 }
' "$references"; then
  echo "Expected drs_uri, path, and sha256 for tutorial/file1.txt through tutorial/file3.txt" >&2
  exit 1
fi

repo="$(new_tutorial_repo)"
cd "$repo"
git config --local user.name git-drs-test
git config --local user.email git-drs-test@example.invalid
git drs add-ref --manifest "$references" --remote "$TEST_REMOTE"

mkdir -p local
run_id="$(basename "$(dirname "$repo")")"
local_verification_file="$test_bin_dir/local-verification.tsv"
for i in 1 2 3; do
  file="local/table$i.tsv"
  printf 'sample\tvalue\n%s\t%s\n' "$i" "$run_id" >"$file"
  printf '%s\t%s\n' "$file" "$(sha256_file "$file")" >>"$local_verification_file"
done
git drs track 'local/*.tsv'
git add .gitattributes tutorial local
git commit --quiet -m "test: add Globus references and local data"
git config --local push.default current
git drs push "$TEST_REMOTE"

while IFS=$'\t' read -r file oid; do
  rm -f ".git/lfs/objects/${oid:0:2}/${oid:2:2}/$oid" "$file"
done <"$local_verification_file"
rm -f tutorial/file{1..3}.txt

git drs pull "$TEST_REMOTE" --access-method globus -I 'tutorial/**'
git drs pull "$TEST_REMOTE" -I 'local/**'

while IFS=$'\t' read -r uri file expected_oid; do
  assert_sha256 "$file" "$expected_oid"
  printf 'PASS Globus file restored: %s (%s)\n' "$file" "$uri"
done < <(tail -n +2 "$references")
while IFS=$'\t' read -r file expected_oid; do
  assert_sha256 "$file" "$expected_oid"
  printf 'PASS local file restored: %s\n' "$file"
done <"$local_verification_file"
git diff --exit-code
echo "Mixed-source tutorial project hydrated in $repo"
