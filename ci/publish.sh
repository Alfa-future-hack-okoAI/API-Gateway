#!/usr/bin/env bash
set -Eeuo pipefail
umask 077
repository=api-gateway; app=okoai-api-gateway; manifest=api-gateway; image_key=GATEWAY_IMAGE; commit_key=GATEWAY_COMMIT; context=.
[[ "$GITHUB_REF" == refs/heads/main-final && "$GITHUB_SHA" =~ ^[a-f0-9]{40}$ ]]
[[ "${GITHUB_REPOSITORY,,}" == "alfa-future-hack-okoai/$repository" ]]
test -n "$GITHUB_TOKEN" && test -n "$DEPLOYMENT_TOKEN"
source_dir="$PWD"
temporary="$(mktemp -d "$RUNNER_TEMP/publish-XXXXXX")"
cleanup() { rm -rf "$temporary"; }
trap cleanup EXIT
cat > "$temporary/askpass" <<'ASKPASS'
#!/usr/bin/env bash
repository=api-gateway; app=okoai-api-gateway; manifest=api-gateway; image_key=GATEWAY_IMAGE; commit_key=GATEWAY_COMMIT; context=.
ASKPASS
chmod 700 "$temporary/askpass"
export GIT_ASKPASS="$temporary/askpass" GIT_TERMINAL_PROMPT=0
printf '%s' "$GITHUB_TOKEN" | docker login ghcr.io --username "$GITHUB_ACTOR" --password-stdin
docker buildx create --name release-builder --driver docker-container --use
image="ghcr.io/alfa-future-hack-okoai/$app"
docker buildx build --platform linux/amd64 --push \
  --tag "$image:$GITHUB_SHA" \
  --label "org.opencontainers.image.source=https://github.com/$GITHUB_REPOSITORY" \
  --label "org.opencontainers.image.revision=$GITHUB_SHA" \
  --cache-from "type=registry,ref=$image:buildcache" \
  --cache-to "type=registry,ref=$image:buildcache,mode=max" \
  --metadata-file "$temporary/app.json" "$context"
digest="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["containerimage.digest"])' "$temporary/app.json")"
printf '%s=%s@%s\n%s=%s\n' "$image_key" "$image" "$digest" "$commit_key" "$GITHUB_SHA" > "$temporary/manifest.env"

git clone --depth 1 --branch main-final https://github.com/Alfa-future-hack-okoAI/Deployment.git "$temporary/Deployment"
git -C "$temporary/Deployment" config user.name 'okoai-release'
git -C "$temporary/Deployment" config user.email '41898282+github-actions[bot]@users.noreply.github.com'
for attempt in 1 2 3 4 5; do
  git -C "$temporary/Deployment" fetch origin main-final
  git -C "$temporary/Deployment" reset --hard origin/main-final
  selected="$temporary/Deployment/images/$manifest.env"
  if [[ -f "$selected" ]]; then
    selected_sha="$(python3 - "$selected" "$commit_key" <<'PY'
import re,sys
lines=dict(line.split('=',1)for line in open(sys.argv[1]).read().splitlines()if line and not line.startswith('#'))
value=lines[sys.argv[2]]
if not re.fullmatch('[0-9a-f]{40}',value):raise SystemExit('Invalid selected source revision')
print(value)
PY
)"
    if [[ "$selected_sha" != "$GITHUB_SHA" ]]; then
      git -C "$source_dir" fetch origin main-final
      if git -C "$source_dir" merge-base --is-ancestor "$GITHUB_SHA" "$selected_sha"; then
        echo 'A newer source revision is already selected; skipping outdated build.'
        exit 0
      fi
      git -C "$source_dir" merge-base --is-ancestor "$selected_sha" "$GITHUB_SHA" || {
        echo 'Selected source history diverged; refusing to overwrite it.' >&2; exit 1;
      }
    fi
  fi
  mkdir -p "$temporary/Deployment/images"
  cp "$temporary/manifest.env" "$selected"
  git -C "$temporary/Deployment" add "images/$manifest.env"
  if git -C "$temporary/Deployment" diff --cached --quiet; then exit 0; fi
  git -C "$temporary/Deployment" commit -m "chore(images): обновить $app до ${GITHUB_SHA:0:12}"
  if git -C "$temporary/Deployment" push origin HEAD:main-final; then exit 0; fi
  sleep "$attempt"
done
echo 'Deployment manifest update did not succeed after five attempts.' >&2
exit 1
