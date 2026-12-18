# Renders one server's world into /maps/$SERVER with the BlueMap CLI.
# Env: SERVER (name), MC_VERSION (optional, for the right textures),
# RENDER_ALWAYS (non-empty: render even if no region file changed).
set -eu
umask 002 # group-writable, so the controller (group 1000) can delete the map

out="/maps/$SERVER"
data="/maps/.data/$SERVER"
mkdir -p "$out" "$data"

# One render per server at a time (nightly CronJob and "Render now").
exec 9>"$data/lock"
if ! flock -n 9; then
  echo "Another render of $SERVER is running."
  exit 0
fi

level=$(sed -n 's/^level-name=//p' /world/server.properties 2>/dev/null | tr -d '\r')
w="/world/${level:-world}"
if [ ! -d "$w" ]; then
  echo "No world yet: start the server once."
  exit 0
fi

# BlueMap reads worlds from 1.13.2 (DataVersion 1631) on; older ones it
# "renders" as an empty map. The controller skips servers it knows are too
# old; this catches the rest (version unknown) by the world's own DataVersion,
# an int tag in level.dat, and leaves a marker the portal shows.
if [ -f "$w/level.dat" ]; then
  # TAG_Int, name length 11, "DataVersion", then the 4-byte value. grep, not
  # ${hex#*...}: dash strips prefixes in quadratic time, and a modpack's level.dat
  # can unpack to megabytes (hours of CPU before BlueMap even starts).
  dv=$(gzip -dc "$w/level.dat" | od -An -tx1 -v | tr -d ' \n' |
    grep -o '03000b4461746156657273696f6e[0-9a-f]\{8\}' | head -n 1 | cut -c29-)
  dv=$((0x${dv:-0}))
  if [ "$dv" -lt 1631 ]; then
    echo "World DataVersion $dv is older than 1.13.2: BlueMap can't map it."
    find "$out" -mindepth 1 -delete
    echo "$dv" >"$out/.unsupported"
    exit 0
  fi
fi
rm -f "$out/.unsupported"

if [ -z "${RENDER_ALWAYS:-}" ] && [ -f "$out/.rendered" ] &&
   [ -z "$(find /world -name '*.mca' -newer "$out/.rendered" -print -quit 2>/dev/null)" ]; then
  echo "Nothing changed since the last render."
  exit 0
fi

c=/tmp/config
mkdir -p "$c/maps" "$c/storages"
cat >"$c/core.conf" <<EOF
accept-download: true
data: "$data"
render-thread-count: 2
scan-for-mod-resources: true
metrics: false
EOF
cat >"$c/webapp.conf" <<EOF
enabled: true
webroot: "$out"
update-settings-file: true
use-cookies: true
EOF
echo 'enabled: false' >"$c/webserver.conf"
cat >"$c/storages/file.conf" <<EOF
storage-type: file
root: "$out/maps"
compression: gzip
EOF

# map <id> <name> <world folder> <dimension> <sorting> <sky> <void> <ambient> <caves below y> [extra config]
map() {
  cat >"$c/maps/$1.conf" <<EOF
world: "$3"
dimension: "$4"
name: "$2"
sorting: $5
sky-color: "$6"
void-color: "$7"
ambient-light: $8
remove-caves-below-y: $9
storage: "file"
${10:-}
EOF
}
# Everything, minus y 90 and up: the Nether's bedrock ceiling and anything
# built on top of it. Cut blocks are drawn as edges, so you look into the caverns.
no_roof='render-mask: [ {}, { subtract: true, min-y: 90 } ]
render-edges: true
edge-light-strength: 8'
# Where is this dimension's terrain, if anyone has been there? Vanilla keeps
# it in <world>/DIM-1 (or DIM1), Paper in <world>_nether/DIM-1, newer
# versions possibly under dimensions/minecraft/<name>.
dim_world() { # <old folder> <new name> <paper suffix>
  for d in "${w}$3" "$w"; do
    if [ -n "$(find "$d" -maxdepth 5 -name '*.mca' \( -path "*/$1/region/*" -o -path "*/minecraft/$2/region/*" \) -print -quit 2>/dev/null)" ]; then
      echo "$d"
      return
    fi
  done
}
map overworld Overworld "$w" minecraft:overworld 0 '#7dabff' '#000000' 0.1 55
nw=$(dim_world DIM-1 the_nether _nether)
if [ -n "$nw" ]; then
  map nether Nether "$nw" minecraft:the_nether 100 '#290000' '#150000' 0.6 -10000
  map nether_no_roof 'Nether (no roof)' "$nw" minecraft:the_nether 110 '#290000' '#150000' 0.6 -10000 "$no_roof"
fi
ew=$(dim_world DIM1 the_end _the_end)
[ -n "$ew" ] && map end End "$ew" minecraft:the_end 200 '#080010' '#080010' 0.6 -10000

set -- -c "$c" -g -r
[ -d /world/mods ] && set -- "$@" -n /world/mods
[ -n "${MC_VERSION:-}" ] && set -- "$@" -v "$MC_VERSION"
java -XX:MaxRAMPercentage=75 -jar /app/cli.jar "$@"
touch "$out/.rendered"
