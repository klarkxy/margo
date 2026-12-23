# Container and YAML configuration review checklist

Focus on container security, build/runtime defects, and YAML parsing hazards:

- **Container privileges and secrets**: Flag containers running with an effective `root` user (after accounting for base-image `USER` directives or Compose `user:` overrides), secrets/tokens/keys baked into `ARG`, `ENV`, or image layers (they persist in layer history even if removed later), `privileged: true`, host network/PID/socket mounts (`/var/run/docker.sock`), and world-writable permissions (`chmod 777`).
- **Dockerfile build and signal bugs**: Watch for unpinned `:latest` base images, `ADD` silently unpacking archives or fetching URLs instead of `COPY`, shell-form `RUN` commands chaining steps with `;` or newlines without `&&`/`set -e` or running pipelines without `pipefail` under a `pipefail`-capable `SHELL` (e.g., `bash`, not POSIX `/bin/sh`), shell-form `CMD`/`ENTRYPOINT` swallowing `SIGTERM` instead of exec-form JSON arrays, and `COPY .` pulling `.env`/`.git` when `.dockerignore` is incomplete.
- **YAML syntax and coercion traps**: Check for duplicate keys silently overriding earlier entries, mis-indented keys placed in the wrong parent mapping, and unquoted YAML 1.1 values coerced unexpectedly (`yes`/`no`/`on`/`off` to booleans, `3.10` to float `3.1`, or leading-zero octal numbers).
- **Compose and service exposure**: Flag local/internal services bound to `0.0.0.0` instead of `127.0.0.1`, missing healthcheck conditions in `depends_on` causing startup races, and host bind mounts exposing sensitive directories.
