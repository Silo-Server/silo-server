#!/usr/bin/env bash
# Test the service startup path with the image's offline checker and no daemon.
set -euo pipefail
root=$(cd "$(dirname "$0")/../rootfs/etc" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# Both container entry points start as root. Stage just the test inputs so
# restrictive host checkout permissions do not prevent the uid change.
if (( EUID == 0 )); then
  for file in silo-omnibus/{lib.sh,recover-redis-aof} s6-overlay/s6-rc.d/svc-redis/run; do
    install -D -m 0644 "$root/$file" "$tmp/rootfs/etc/$file"
  done
  install -D -m 0644 "$0" "$tmp/tests/redis-aof.sh"
  chown -R redis:redis "$tmp"
  setpriv --reuid=redis --regid=redis --init-groups -- /bin/bash "$tmp/tests/redis-aof.sh"
  exit 0
fi
command -v redis-check-aof >/dev/null
cd "$tmp"
cp -R "$root/silo-omnibus" .
# Redirect container paths to the fixture and stop at the handoff to s6.
# shellcheck disable=SC2016 # Expand PWD in the generated service script.
sed -e 's|/etc/silo-omnibus|./silo-omnibus|g' -e 's|/config/|"$PWD"/|g' \
    -e '/^source /a\
enabled() { return 0; }
' "$root/s6-overlay/s6-rc.d/svc-redis/run" > run
# The readiness monitor must not inherit the daemon lock. Both the helper
# and the daemon must inherit it, even after the service script exits.
cat > s6-notifyoncheck <<'SH'
#!/bin/sh
if ( : >&9 ) 2>/dev/null; then echo 'Readiness inherited the lock' >&2; exit 1; fi
shift 5
exec "$@"
SH
cat > s6-setuidgid <<'SH'
#!/bin/sh
[ "$1" = redis ] || exit 1
shift
# Redis closes nonstandard descriptors when it re-executes.
if [ "$1" = redis-server ]; then exec 9>&-; else ( : >&9 ) || exit 1; fi
exec 7<>.redis.lock
if flock -n 7; then echo 'Missing Redis lock' >&2; exit 1; fi
if [ "$1" = redis-server ]; then touch started; exit 0; fi
exec "$@"
SH
chmod +x s6-setuidgid s6-notifyoncheck
export PATH="$PWD:$PATH"
printf '%s' $'*2\r\n$6\r\nSELECT\r\n$1\r\n0\r\n' > prefix
printf '%s' $'*1\r\n$5\r\nMULTI\r\n' > multi
printf '%s' $'*2\r\n$3\r\nDEL\r\n$1\r\nx\r\n' > delete
head -c 512 /dev/zero > zeros
dir=redis/appendonlydir
first=$dir/appendonly.aof.1.incr.aof
last=$dir/appendonly.aof.2.incr.aof
backup=$dir/.before-repair
stage=$dir/.aof-recovery
pending=$dir/.aof-repair-pending
start() {
  rm -f started
  bash run 2>log || { cat log >&2; exit 1; }
  test -f started
  test -n "$(find .redis.lock -perm 0600)"
}
for scenario in presync pendinglink pendingfile nulmanifest zeros postsync dangling \
  unterminated duplicate unsafe linked transaction repeat interrupted healthy middle \
  mixed earlier custom inside partial broken swallowed terminator empty large extended symlink copy syncfail base rdb; do
  echo "Testing $scenario"
  mkdir -p "$dir"
  manifest=$dir/appendonly.aof.manifest
  printf 'file %s seq 1 type i\nfile %s seq 2 type i startoffset 0 endoffset 1' "${first##*/}" "${last##*/}" > "$manifest"
  if [[ $scenario == extended ]]; then printf ' future 2' >> "$manifest"; fi
  if [[ $scenario == duplicate ]]; then printf ' seq 2' >> "$manifest"; fi
  if [[ $scenario != unterminated ]]; then echo >> "$manifest"; fi
  cp prefix "$first"
  cp prefix "$last"
  case $scenario in
    presync)
      cat > ./sync <<'SH'
#!/bin/sh
test ! -d "$1"
SH
      chmod +x sync
      ;;
    pendinglink) ln -s . "$pending" ;;
    pendingfile) echo occupied > "$pending"; echo previous > "$backup" ;;
    nulmanifest) { printf '#'; cat zeros; echo; } >> "$manifest" ;;
    copy) printf '#!/bin/sh\nexit 1\n' > ./ln; chmod +x ln ;;
    syncfail) printf '#!/bin/sh\nexit 1\n' > ./sync; chmod +x sync ;;
    rdb)
      # Empty RDB with an EOF opcode and disabled checksum.
      printf 'REDIS0012\377\0\0\0\0\0\0\0\0' > "$dir/appendonly.aof.1.base.rdb"
      printf 'file appendonly.aof.1.base.rdb seq 1 type b\nfile appendonly.aof.2.incr.aof seq 2 type i\n' > "$manifest"
      ;;
    base)
      cp prefix "$dir/appendonly.aof.1.base.aof"
      printf 'file appendonly.aof.1.base.aof seq 1 type b\nfile appendonly.aof.1.incr.aof seq 1 type h\nfile appendonly.aof.2.incr.aof seq 2 type i\n' > "$manifest"
      ;;
    transaction) cat multi >> "$last" ;;
    middle|mixed) printf 'bad\r\n' >> "$last"; cat delete >> "$last" ;;
    earlier) printf 'bad\r\n' >> "$first" ;;
    custom)
      echo 'appenddirname custom' > redis/redis.conf
      cp prefix "$backup"
      mkdir "$dir/.aof-repair-pending"
      printf '#!/bin/sh\nexit 1\n' > ./sync
      chmod +x sync
      ;;
    inside) cat multi delete >> "$last" ;;
    partial) head -c 12 multi >> "$last" ;;
    broken) cat multi delete >> "$last"; printf 'bad\r\n' >> "$last"; cat delete >> "$last" ;;
    # A corrupt length makes the later DEL look like part of the SET value,
    # even when the line ending before it is damaged too.
    swallowed) printf '%s' $'*3\r\n$3\r\nSET\r\n$1\r\nx\r\n$300\r\nyX\n' >> "$last"; cat delete >> "$last" ;;
    # Redis applies a final command that lost only its line ending.
    terminator) head -c 18 delete >> "$last"; head -c 2 zeros >> "$last" ;;
    empty) : > "$last" ;;
    large) head -c 131072 /dev/zero >> "$last" ;;
    interrupted) mkdir "$stage"; ln "$first" "$stage/${first##*/}" ;;
    dangling) rm "$manifest"; ln -s missing "$manifest" ;;
    unsafe) ln -s missing "$backup" ;;
    linked) ln "$last" "$backup" ;;
    symlink) mv "$last" target; ln -s ../../target "$last" ;;
  esac
  case $scenario in healthy|middle|pendinglink|terminator) ;; *) cat zeros >> "$last" ;; esac
  chmod 0640 "$last"
  if [[ $scenario == symlink ]]; then cp target snapshot; fi
  cp -R redis original
  if [[ $scenario == postsync ]]; then
    # Fail the directory sync after the new file has become visible.
    cat > ./sync <<'SH'
#!/bin/sh
if [ -d "$1" ] && [ -f "$1/.before-repair" ] && [ ! -e "$1/.aof-recovery/appendonly.aof.2.incr.aof" ]; then exit 1; fi
exit 0
SH
    chmod +x ./sync
    rm -f started
    for attempt in 1 2; do
      if bash run 2>log || [[ -e started ]]; then
        echo "Started without confirming publication on attempt $attempt" >&2
        exit 1
      fi
      cmp prefix "$last"
    done
    rm ./sync
  fi
  start
  rm -f ln
  case $scenario in
    zeros|postsync|linked|transaction|inside|partial|repeat|interrupted|empty|large|extended|copy|base|rdb)
      if [[ $scenario == empty ]]; then test ! -s "$last"; else cmp prefix "$last"; fi
      cmp "original/${last#redis/}" "$backup"
      test -n "$(find "$last" -perm 0640)"
      (cd "$dir" && redis-check-aof appendonly.aof.manifest >/dev/null)
      if [[ $scenario == repeat ]]; then
        cat delete zeros >> "$last"
        cp "$last" damaged
        start
        cmp damaged "$backup"
        cat prefix delete | cmp - "$last"
      fi
      # A confirmed recovery must no longer depend on sync at every start.
      printf '#!/bin/sh\nexit 1\n' > ./sync
      chmod +x sync
      mkdir -p "$stage"
      ln "$first" "$stage/${first##*/}"
      start
      test ! -s log
      test ! -e "$stage"
      ;;
    presync)
      test ! -e "$pending"
      cmp "original/${last#redis/}" "$last"
      rm ./sync
      start
      cmp prefix "$last"
      ;;
    pendinglink) test -L "$pending"; cmp prefix "$last" ;;
    healthy|middle|custom) test ! -s log; diff -r original redis ;;
    dangling|unsafe)
      test -s log
      if [[ $scenario == dangling ]]; then test -L "$manifest"; else test -L "$backup"; fi
      cmp "original/${last#redis/}" "$last"
      ;;
    symlink)
      test -s log
      test -L "$last"
      cmp snapshot target
      rm target snapshot
      ;;
    *) test -s log; start; diff -r original redis ;;
  esac
  rm -f sync
  rm -rf redis original
done
chmod 0644 .redis.lock
exec 8<>.redis.lock
flock -n 8
rm -f started
if bash run || [[ -e started ]]; then echo 'Started during recovery' >&2; exit 1; fi
test -n "$(find .redis.lock -perm 0600)"
exec 8>&-
mv .redis.lock lock-target
ln -s lock-target .redis.lock
if bash run || [[ -e started ]]; then echo 'Accepted a symlink as lock' >&2; exit 1; fi
