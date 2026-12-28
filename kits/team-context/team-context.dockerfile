# syntax=docker/dockerfile:1
FROM debian:bookworm-slim AS tools
RUN apt-get update && apt-get install -y --no-install-recommends gh

COPY olympus-agent /tmp/olympus-agent
RUN set -eu; machine="$(od -An -tu1 -j18 -N2 /tmp/olympus-agent | tr -s ' ' | sed 's/^ //')"; \
    case "$(dpkg --print-architecture):$machine" in \
      amd64:62\ 0|arm64:183\ 0) ;; \
      *) echo "Prepare olympus-agent for the kit target architecture" >&2; exit 1 ;; \
    esac

FROM scratch
COPY --from=tools --chmod=0755 /tmp/olympus-agent /usr/share/sandbox/kit/team-context/olympus-agent
COPY --from=tools --chmod=0755 /tmp/olympus-agent /usr/local/bin/olympus-agent
COPY --from=tools /usr/bin/gh /usr/local/bin/gh
COPY --chmod=0755 \
  scripts/pr-approvals.sh \
  scripts/pr-watch.sh \
  scripts/whoami.sh \
  scripts/wt.sh \
  /usr/share/sandbox/kit/team-context/scripts/
COPY --chmod=0644 README.md /usr/share/sandbox/kit/team-context/
