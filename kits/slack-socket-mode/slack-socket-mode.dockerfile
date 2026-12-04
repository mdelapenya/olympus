# syntax=docker/dockerfile:1
FROM scratch
COPY --chmod=0755 slack-listen.mjs /usr/share/sandbox/kit/slack-socket-mode/
COPY --chmod=0644 README.md /usr/share/sandbox/kit/slack-socket-mode/
