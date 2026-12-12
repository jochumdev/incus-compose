# Local overlay on top of the upstream Mailu admin image.
# Replaces /start.py with a version that fixes ownership of /data and /dkim
# in-process instead of forking one `chown` per file via `xargs -n1`.
#
# start.py is a copy of upstream core/admin/start.py (master) with only the
# chown block patched. Re-sync it when bumping the base image:
#   https://raw.githubusercontent.com/Mailu/Mailu/master/core/admin/start.py
ARG MAILU_ADMIN_IMAGE=ghcr.io/mailu/admin:master
FROM ${MAILU_ADMIN_IMAGE}

COPY --chmod=0755 start.py /start.py
