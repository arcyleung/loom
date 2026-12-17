#!/bin/sh
set -eu

if [ -d /mnt/ssh ]; then
  rm -rf /root/.ssh
  mkdir -p /root/.ssh
  chmod 700 /root/.ssh
  # Stage directories and regular files (dereferencing valid file symlinks)
  # with root ownership and strict modes so OpenSSH accepts config and keys
  # regardless of host UID or group-writable permissions.
  (
    cd /mnt/ssh
    find . -type d -exec sh -c '
      for d; do
        [ "$d" = "." ] && continue
        mkdir -p "/root/.ssh/$d"
        chmod 700 "/root/.ssh/$d"
      done
    ' _ {} +
    find . \( -type f -o -type l \) -exec sh -c '
      for f; do
        [ -f "$f" ] || continue
        cp -L "$f" "/root/.ssh/$f"
        case "$f" in
          *.pub) chmod 644 "/root/.ssh/$f" ;;
          *) chmod 600 "/root/.ssh/$f" ;;
        esac
      done
    ' _ {} +
  )
  chown -R root:root /root/.ssh
fi

exec /app/loom "$@"
