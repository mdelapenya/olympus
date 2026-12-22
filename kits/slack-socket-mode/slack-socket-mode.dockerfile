# syntax=docker/dockerfile:1
FROM debian:bookworm-slim AS tools
COPY olympus-agent /tmp/olympus-agent
RUN set -eu; machine="$(od -An -tu1 -j18 -N2 /tmp/olympus-agent | tr -s ' ' | sed 's/^ //')"; \
    case "$(dpkg --print-architecture):$machine" in \
      amd64:62\ 0|arm64:183\ 0) ;; \
      *) echo "Prepare olympus-agent for the kit target architecture" >&2; exit 1 ;; \
    esac

FROM scratch
COPY --from=tools --chmod=0755 /tmp/olympus-agent /usr/share/sandbox/kit/slack-socket-mode/olympus-agent
COPY --chmod=0644 README.md /usr/share/sandbox/kit/slack-socket-mode/
