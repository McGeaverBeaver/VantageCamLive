#!/usr/bin/env bash
# ==============================================================================
#  VantageCam Live - local build & publish
#
#  Does on a build server what .github/workflows/docker-build.yml did on
#  GitHub Actions, so the image can be published without Actions minutes:
#
#    * amd64 image with the Intel VAAPI drivers   (ARCH=amd64 INCLUDE_INTEL=true)
#        tags: <sha>  +  latest (only from main/master at origin's head)  +  X.Y.Z / X.Y (git tag vX.Y.Z)
#    * arm64 image without Intel                   (ARCH=arm64 INCLUDE_INTEL=false)
#        tags: <sha>-arm64  +  latest-arm64 (main/master only); built on main/master or a v* tag
#    * OCI labels (source / revision / version / created) like metadata-action
#    * build cache kept in the registry instead of the Actions cache
#
#  Usage:   ./build.sh [options]
#    --pull            git pull --ff-only first (what a push to GitHub used to do)
#    --no-push         build only, load the amd64 image into the local docker
#    --arm64           also build the arm64 image (needs QEMU; slow)
#    --amd64-only      skip arm64 even on main (default: arm64 is built on main/tags)
#    --tag vX.Y.Z      publish this version (tags X.Y.Z, X.Y) - HEAD must be clean
#    --allow-dirty     build with uncommitted changes (sha tag is then approximate)
#    --no-cache        ignore the build cache
#    --registry R      default ghcr.io          (or REGISTRY=...)
#    --image   NAME    default mcgeaverbeaver/vantagecamlive   (or IMAGE=...)
#    -h | --help
#
#  Registry login, in order of preference:
#    1. the GitHub CLI: `gh auth login -s write:packages` once, and this script
#       takes the token from `gh auth token` (same login git uses for --pull)
#    2. GHCR_USER + GHCR_TOKEN in the environment or ~/.config/vantagecam/build.env
#    3. an existing `docker login ghcr.io` session
#  With --no-push no login is needed.
#
#  Typical cron / one-liner on the build box:
#      cd ~/vantagecam && ./build.sh --pull --amd64-only
# ==============================================================================
set -euo pipefail

REGISTRY="${REGISTRY:-ghcr.io}"
IMAGE="${IMAGE:-mcgeaverbeaver/vantagecamlive}"
BUILDER_NAME="${BUILDER_NAME:-vantagecam}"
ENV_FILE="${VANTAGECAM_BUILD_ENV:-$HOME/.config/vantagecam/build.env}"

PULL=0 PUSH=1 WANT_ARM64="" ALLOW_DIRTY=0 NO_CACHE=0 VERSION_TAG=""
ORIG_ARGS=("$@")
while [ $# -gt 0 ]; do
    case "$1" in
        --pull) PULL=1 ;;
        --no-push) PUSH=0 ;;
        --arm64) WANT_ARM64=1 ;;
        --amd64-only) WANT_ARM64=0 ;;
        --tag) VERSION_TAG="${2:-}"; shift ;;
        --allow-dirty) ALLOW_DIRTY=1 ;;
        --no-cache) NO_CACHE=1 ;;
        --registry) REGISTRY="${2:-}"; shift ;;
        --image) IMAGE="${2:-}"; shift ;;
        -h|--help) sed -n '2,32p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "unknown option: $1 (try --help)" >&2; exit 2 ;;
    esac
    shift
done

cd "$(dirname "$(readlink -f "$0")")"
log()  { printf '\033[1;34m[build]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[build] WARNING:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m[build] ERROR:\033[0m %s\n' "$*" >&2; exit 1; }

# --- prerequisites -------------------------------------------------------------
command -v git >/dev/null || die "git is not installed"
command -v docker >/dev/null || die "docker is not installed (https://docs.docker.com/engine/install/ubuntu/)"
docker info >/dev/null 2>&1 || die "cannot talk to the docker daemon (is the service running? are you in the docker group?)"
docker buildx version >/dev/null 2>&1 || die "docker buildx is missing: apt install docker-buildx (Ubuntu) or docker-buildx-plugin (Docker repo)"

# --- source state --------------------------------------------------------------
if [ "$PULL" = "1" ]; then
    log "Pulling the latest commits (fast-forward only)..."
    BEFORE="$(git rev-parse HEAD)"
    git pull --ff-only
    if ! git diff --quiet "$BEFORE" HEAD -- build.sh; then
        # The pull changed this very script: a running bash keeps executing
        # the old code, so start over with the new one (minus --pull).
        log "build.sh itself was updated - restarting with the new version..."
        ARGS=(); for a in "${ORIG_ARGS[@]}"; do [ "$a" = "--pull" ] || ARGS+=("$a"); done
        exec "$0" "${ARGS[@]}"
    fi
fi
BRANCH="$(git rev-parse --abbrev-ref HEAD)"
SHA="$(git rev-parse HEAD)"
SHORT_SHA="$(git rev-parse --short=7 HEAD)"
DIRTY=0; git diff --quiet && git diff --cached --quiet || DIRTY=1
if [ "$DIRTY" = "1" ]; then
    if [ "$ALLOW_DIRTY" = "1" ]; then
        warn "working tree has uncommitted changes - the image will not match commit $SHORT_SHA"
    else
        die "working tree has uncommitted changes; commit them or pass --allow-dirty"
    fi
fi
IS_DEFAULT=0; case "$BRANCH" in main|master) IS_DEFAULT=1 ;; esac

# A git tag vX.Y.Z on HEAD publishes semver tags, exactly like a tag push did.
if [ -z "$VERSION_TAG" ]; then
    VERSION_TAG="$(git tag --points-at HEAD 2>/dev/null | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+' | sort -V | tail -n1 || true)"
fi
SEMVER="" SEMVER_MM=""
if [ -n "$VERSION_TAG" ]; then
    case "$VERSION_TAG" in
        v[0-9]*.[0-9]*.[0-9]*) ;;
        *) die "--tag must look like vX.Y.Z (got '$VERSION_TAG')" ;;
    esac
    [ "$DIRTY" = "1" ] && die "refusing to publish version $VERSION_TAG from a dirty tree"
    SEMVER="${VERSION_TAG#v}"
    SEMVER_MM="${SEMVER%.*}"
fi
DOCKERFILE_VERSION="$(sed -n 's/^ARG VERSION=//p' Dockerfile | head -n1)"
if [ -n "$SEMVER" ] && [ -n "$DOCKERFILE_VERSION" ] && [ "$SEMVER" != "$DOCKERFILE_VERSION" ]; then
    warn "git tag says $SEMVER but Dockerfile ARG VERSION is $DOCKERFILE_VERSION"
fi

# --- cheap gate the Actions workflow never had: do not publish a broken image --
log "Syntax-checking shell and Python sources..."
bash -n start.sh || die "start.sh does not parse"
python3 - <<'EOF' || die "a Python module does not compile"
import ast, glob, sys
bad = 0
for f in sorted(glob.glob("*.py")):
    try:
        ast.parse(open(f, encoding="utf-8").read(), filename=f)
    except SyntaxError as e:
        print(f"{f}: {e}"); bad += 1
sys.exit(1 if bad else 0)
EOF

# --- what gets built -----------------------------------------------------------
BUILD_ARM64="$WANT_ARM64"
if [ -z "$BUILD_ARM64" ]; then
    # the workflow only built arm64 from main/master or a tag
    if [ "$IS_DEFAULT" = "1" ] || [ -n "$SEMVER" ]; then BUILD_ARM64=1; else BUILD_ARM64=0; fi
fi
[ "$PUSH" = "0" ] && BUILD_ARM64="${WANT_ARM64:-0}"

# Only the newest commit moves latest / latest-arm64 (see CONTRIBUTING.md):
# an out-of-date checkout still publishes its <sha> (and version) tags, but
# never rolls latest back to older code than main.
PUBLISH_LATEST="$IS_DEFAULT"
if [ "$IS_DEFAULT" = "1" ] && [ "$PUSH" = "1" ]; then
    REMOTE_HEAD="$(git ls-remote origin "refs/heads/$BRANCH" 2>/dev/null | cut -f1 || true)"
    if [ -z "$REMOTE_HEAD" ]; then
        warn "could not read origin/$BRANCH - not moving latest (use --pull, or check the network)"
        PUBLISH_LATEST=0
    elif [ "$REMOTE_HEAD" != "$SHA" ]; then
        warn "HEAD $SHORT_SHA is not origin/$BRANCH (${REMOTE_HEAD:0:7}) - not moving latest; run with --pull"
        PUBLISH_LATEST=0
    fi
fi

REF="$REGISTRY/$IMAGE"
AMD64_TAGS=("$REF:$SHORT_SHA")
[ "$PUBLISH_LATEST" = "1" ] && AMD64_TAGS+=("$REF:latest")
[ -n "$SEMVER" ] && AMD64_TAGS+=("$REF:$SEMVER" "$REF:$SEMVER_MM")
ARM64_TAGS=("$REF:$SHORT_SHA-arm64")
[ "$PUBLISH_LATEST" = "1" ] && ARM64_TAGS+=("$REF:latest-arm64")

CREATED="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
LABELS=(
    --label "org.opencontainers.image.source=https://github.com/McGeaverBeaver/VantageCamLive"
    --label "org.opencontainers.image.revision=$SHA"
    --label "org.opencontainers.image.version=${SEMVER:-$BRANCH}"
    --label "org.opencontainers.image.created=$CREATED"
    --label "org.opencontainers.image.title=VantageCamLive"
    --label "org.opencontainers.image.vendor=Cook's Bay Labs"
    --label "org.opencontainers.image.authors=Cook's Bay Labs <https://cooksbaylabs.dev>"
    --label "org.opencontainers.image.url=https://github.com/McGeaverBeaver/VantageCamLive"
)

log "Branch $BRANCH @ $SHORT_SHA${SEMVER:+ (version $SEMVER)}${DIRTY:+}"
log "amd64 tags: ${AMD64_TAGS[*]}"
[ "$BUILD_ARM64" = "1" ] && log "arm64 tags: ${ARM64_TAGS[*]}"
[ "$PUSH" = "1" ] || log "push disabled - the amd64 image is loaded into the local docker instead"

# --- registry login -----------------------------------------------------------
if [ "$PUSH" = "1" ]; then
    if [ -f "$ENV_FILE" ]; then
        set -a
        # shellcheck disable=SC1090
        . "$ENV_FILE"
        set +a
    fi
    # gh prefers a GH_TOKEN/GITHUB_TOKEN from the environment over the
    # account you logged in with in the browser. A stale one exported in a
    # profile then silently breaks every call, so gh is always run without them.
    GH=(env -u GH_TOKEN -u GITHUB_TOKEN gh)
    for v in GH_TOKEN GITHUB_TOKEN; do
        [ -n "${!v:-}" ] && warn "$v is exported in this shell and is being ignored for gh (remove it from your profile if it is stale)"
    done
    HAVE_GH=0
    if command -v gh >/dev/null && "${GH[@]}" auth status -h github.com >/dev/null 2>&1; then HAVE_GH=1; fi
    GH_TOKEN_VALUE="" GH_USER=""
    if [ "$HAVE_GH" = "1" ]; then
        GH_TOKEN_VALUE="$("${GH[@]}" auth token -h github.com 2>/dev/null || true)"
        GH_USER="$("${GH[@]}" api user -q .login 2>/dev/null || true)"
        case "$GH_USER" in (*[!A-Za-z0-9-]*|"") GH_USER="";; esac   # must be a login, not an error body
        [ -n "$GH_USER" ] || GH_USER="$("${GH[@]}" auth status -h github.com 2>&1 | sed -n 's/.*\(account\|as\) \([A-Za-z0-9-]*\).*/\2/p' | head -n1)"
        if [ -n "$GH_TOKEN_VALUE" ] && ! "${GH[@]}" auth status -h github.com 2>&1 | grep -q 'write:packages'; then
            warn "the gh login has no write:packages scope - run: gh auth refresh -h github.com -s write:packages"
        fi
    fi

    try_login() {   # $1 user, $2 token, $3 source
        [ -n "$2" ] || return 1
        log "Logging in to $REGISTRY as $1 (token from $3)..."
        printf '%s' "$2" | docker login "$REGISTRY" -u "$1" --password-stdin >/dev/null 2>&1
    }
    if [ -n "${GHCR_TOKEN:-}" ] || [ -n "$GH_TOKEN_VALUE" ]; then
        # GHCR checks the token, not the spelling of the user, so any sensible
        # name works; the image owner is the last resort.
        ENV_USER="${GHCR_USER:-${GH_USER:-${IMAGE%%/*}}}"
        if try_login "$ENV_USER" "${GHCR_TOKEN:-}" "environment/build.env"; then
            :
        else
            [ -n "${GHCR_TOKEN:-}" ] && warn "the GHCR_TOKEN from the environment was refused by $REGISTRY"
            try_login "${GH_USER:-$ENV_USER}" "$GH_TOKEN_VALUE" "GitHub CLI" \
                || die "login to $REGISTRY failed. Fix one of: a valid GHCR_TOKEN with write:packages, or 'gh auth login -h github.com -w -s write:packages' (and remove any stale GH_TOKEN/GITHUB_TOKEN/GHCR_TOKEN exports from your profile)"
        fi
    else
        log "No gh login or GHCR_TOKEN - relying on an existing 'docker login $REGISTRY' session"
    fi
fi

# --- builder (docker-container driver = multi-arch + registry cache) ------------
if ! docker buildx inspect "$BUILDER_NAME" >/dev/null 2>&1; then
    log "Creating buildx builder '$BUILDER_NAME'..."
    docker buildx create --name "$BUILDER_NAME" --driver docker-container --bootstrap >/dev/null
fi
docker buildx use "$BUILDER_NAME"
if [ "$BUILD_ARM64" = "1" ]; then
    if ! docker buildx inspect "$BUILDER_NAME" | grep -q 'linux/arm64'; then
        log "Installing QEMU user emulation for arm64 (one-off, needs root in docker)..."
        docker run --privileged --rm tonistiigi/binfmt --install arm64 >/dev/null \
            || die "could not install QEMU for arm64 - use --amd64-only"
        docker buildx inspect "$BUILDER_NAME" --bootstrap >/dev/null
    fi
fi

# --- build ------------------------------------------------------------------------
cache_args() {
    local arch="$1"
    [ "$NO_CACHE" = "1" ] && { echo "--no-cache"; return; }
    if [ "$PUSH" = "1" ]; then
        echo "--cache-from type=registry,ref=$REF:buildcache-$arch --cache-to type=registry,ref=$REF:buildcache-$arch,mode=max"
    else
        mkdir -p .buildcache
        echo "--cache-from type=local,src=.buildcache/$arch --cache-to type=local,dest=.buildcache/$arch,mode=max"
    fi
}
tag_args() { local t; for t in "$@"; do printf -- '--tag %s ' "$t"; done; }

START=$(date +%s)
log "Building linux/amd64 (Intel drivers included)..."
# shellcheck disable=SC2046
docker buildx build . \
    --platform linux/amd64 \
    --build-arg ARCH=amd64 --build-arg INCLUDE_INTEL=true \
    "${LABELS[@]}" \
    $(tag_args "${AMD64_TAGS[@]}") \
    $(cache_args amd64) \
    $([ "$PUSH" = "1" ] && echo "--push" || echo "--load") \
    --provenance=false

if [ "$BUILD_ARM64" = "1" ]; then
    log "Building linux/arm64 (no Intel drivers) - this is emulated and slow..."
    # shellcheck disable=SC2046
    docker buildx build . \
        --platform linux/arm64 \
        --build-arg ARCH=arm64 --build-arg INCLUDE_INTEL=false \
        "${LABELS[@]}" \
        $(tag_args "${ARM64_TAGS[@]}") \
        $(cache_args arm64) \
        --push \
        --provenance=false
fi

ELAPSED=$(( $(date +%s) - START ))
log "Done in $((ELAPSED / 60))m $((ELAPSED % 60))s."
if [ "$PUSH" = "1" ]; then
    log "Published:"
    for t in "${AMD64_TAGS[@]}"; do echo "    $t"; done
    [ "$BUILD_ARM64" = "1" ] && for t in "${ARM64_TAGS[@]}"; do echo "    $t"; done
    [ "$IS_DEFAULT" = "1" ] && log "Deploy with:  docker compose pull && docker compose up -d"
else
    log "Local image: ${AMD64_TAGS[0]}   (run: docker compose up -d after setting image: to it)"
fi
