#!/usr/bin/env bash
# tend (bash edition): simple declarative system config for Arch Linux.
#
# Same config format and behaviour as the Go version, pacman-family only
# (pacman, paru, yay). State is kept as plain text lists, one item per line,
# in ~/.local/state/tend/; it is not shared with the Go version's state.json.

set -euo pipefail
shopt -u patsub_replacement 2>/dev/null || true # keep "&" literal in ${x//a/b}

TEND_DIR=$HOME/tend
STATE_DIR=${XDG_STATE_HOME:-$HOME/.local/state}/tend/bash
MODULE_FILE=module.conf
HOST_SECTIONS="package_manager modules packages services user_services variables"
MODULE_SECTIONS="modules packages services user_services files variables"

# Never removed, whether dropped from the config or dragged along by a removal.
PROTECTED=(base filesystem glibc bash coreutils util-linux shadow pam sudo
	pacman systemd systemd-libs systemd-sysvcompat
	linux linux-lts linux-zen linux-hardened linux-firmware
	mkinitcpio dracut grub efibootmgr cryptsetup lvm2 e2fsprogs btrfs-progs)

usage() {
	cat <<'EOF'
tend - simple declarative system config (bash edition, Arch Linux)

Usage: tend <host> [--dry-run] [--yes] [--no-prune]

Makes this machine match ~/tend/<host>.conf: installs its packages, copies
its modules' files into place, enables its services, and cleanly removes
whatever an earlier run applied that is no longer in the config.

  --dry-run    show what would be done, change nothing
  --yes        don't ask for confirmation
  --no-prune   don't remove anything, only add and update

The config lives in ~/tend:

  desktop.conf          a host
  base/                 a module: module.conf plus the files it installs
    module.conf
    bashrc
    nvim/

  # desktop.conf                    # base/module.conf
  package_manager paru              packages
  modules base gaming                 git  neovim
                                    services
  packages                            sshd
    nvidia                          user_services
                                      syncthing
  variables                         files
    font_size = 14                    bashrc -> ~/.bashrc
                                      nvim   -> ~/.config/nvim
                                      kitty.conf => ~/.config/kitty/kitty.conf
                                    variables
                                      font_size = 11

Hosts take package_manager (pacman, paru or yay), modules, packages,
services, user_services and variables. Modules take the same except
package_manager, plus files: source -> destination copies the file as it is,
source => destination treats it as a template and replaces {{name}} by the
variable's value. {{hostname}}, {{user}} and {{home}} are built in.
Destinations may use variables either way.
EOF
}

die() {
	printf 'tend: %s\n' "$*" >&2
	exit 1
}

usage_error() {
	usage >&2
	printf '\ntend: %s\n' "$*" >&2
	exit 2
}

# ---- small helpers ----------------------------------------------------------

# trim STRING: result in REPLY (no subshell).
trim() {
	local s=$1
	s=${s#"${s%%[![:space:]]*}"}
	s=${s%"${s##*[![:space:]]}"}
	REPLY=$s
}

# dedup ARRAYNAME: drop repeats, keep first-seen order.
dedup() {
	local -n _arr=$1
	local -A _seen=()
	local -a _out=()
	local x
	for x in "${_arr[@]}"; do
		if [[ -z ${_seen[$x]+x} ]]; then
			_seen[$x]=1
			_out+=("$x")
		fi
	done
	_arr=("${_out[@]}")
}

bad_name() { [[ -z $1 || $1 == */* || $1 == *\\* || $1 == .* ]]; }

join_by() {
	local sep=$1 out="" x
	shift
	for x in "$@"; do out+=${out:+$sep}$x; done
	REPLY=$out
}

SUDO=(sudo) # prefix for commands that need root
if ((EUID == 0)); then SUDO=(); fi

# run CMD...: echo and run, or only describe it in a dry run.
run() {
	if ((DRY)); then
		echo "  would run: $*"
	else
		echo "  \$ $*"
		"$@"
	fi
}

confirm() {
	local answer
	read -r -p "$1 [y/N] " answer || answer=""
	[[ ${answer,,} == y || ${answer,,} == yes ]]
}

# ---- reading the config -----------------------------------------------------

# parse_conf PATH ALLOWED_SECTIONS: fills the F_* variables from one file.
parse_conf() {
	local path=$1 allowed=$2 line body section="" n=0 name value src dest kind seen_pm=0
	local -a words
	F_PM=""
	F_MODULES=() F_PACKAGES=() F_SERVICES=() F_USER_SERVICES=()
	F_VAR_NAMES=() F_VAR_VALUES=() F_SRC=() F_DEST=() F_WHERE=() F_TPL=()
	while IFS= read -r line || [[ -n $line ]]; do
		n=$((n + 1))
		line=${line%$'\r'}
		trim "$line"
		body=$REPLY
		if [[ -z $body || $body == '#'* ]]; then continue; fi
		if [[ $line != [[:space:]]* ]]; then
			section=${body%%[[:space:]]*}
			trim "${body#"$section"}"
			body=$REPLY
			if [[ " $allowed " != *" $section "* ]]; then
				die "$path:$n: unknown section \"$section\" (allowed here: ${allowed// /, })"
			fi
			if [[ -z $body ]]; then continue; fi
		elif [[ -z $section ]]; then
			die "$path:$n: indented line before any section"
		fi
		case $section in
		variables) # no inline comments: values such as #1e1e2e are common
			[[ $body == *=* ]] || die "$path:$n: expected  name = value"
			trim "${body%%=*}"
			name=$REPLY
			trim "${body#*=}"
			value=$REPLY
			[[ $name =~ ^[A-Za-z_][A-Za-z0-9_-]*$ ]] || die "$path:$n: expected  name = value"
			if [[ ${#value} -ge 2 && $value == '"'*'"' ]]; then
				value=${value:1:${#value}-2} # quotes keep surrounding spaces
			fi
			F_VAR_NAMES+=("$name")
			F_VAR_VALUES+=("$value")
			;;
		files) # the first arrow splits the line: -> copies, => is a template
			[[ $body =~ ^([^=-]|=[^>]|-[^>])*([-=])\> ]] ||
				die "$path:$n: expected  source -> destination  (or => for a template)"
			kind=files
			if [[ ${BASH_REMATCH[2]} == "=" ]]; then kind=templates; fi
			trim "${BASH_REMATCH[0]%??}"
			src=$REPLY
			trim "${body:${#BASH_REMATCH[0]}}"
			dest=$REPLY
			[[ -n $src && -n $dest ]] ||
				die "$path:$n: expected  source -> destination  (or => for a template)"
			F_SRC+=("$src")
			F_DEST+=("$dest")
			F_WHERE+=("$path:$n")
			F_TPL+=("$kind")
			;;
		*)
			body=" $body"
			body=${body%%[[:space:]]'#'*} # trailing comment
			read -ra words <<<"$body"
			case $section in
			package_manager)
				if ((${#words[@]} != 1 || seen_pm)); then
					die "$path:$n: package_manager takes exactly one name"
				fi
				F_PM=${words[0]}
				seen_pm=1
				;;
			modules) F_MODULES+=("${words[@]}") ;;
			packages) F_PACKAGES+=("${words[@]}") ;;
			services) F_SERVICES+=("${words[@]}") ;;
			user_services) F_USER_SERVICES+=("${words[@]}") ;;
			esac
			;;
		esac
	done <"$path"
}

names_in() { # names_in GLOB-SUFFIX: comma list in REPLY
	local -a out=()
	local p
	for p in "$TEND_DIR"/$1; do
		[[ -e $p ]] || continue
		if [[ $1 == *.conf && $1 != */* ]]; then
			p=${p##*/}
			out+=("${p%.conf}")
		else
			p=${p%/*}
			out+=("${p##*/}")
		fi
	done
	join_by ", " "${out[@]}"
}

declare -A SEEN_MODULE=() VARS=()
MODULES=() PACKAGES=() SERVICES=() USER_SERVICES=()
MAP_MOD=() MAP_SRC=() MAP_DEST=() MAP_WHERE=() MAP_TPL=()
PM=pacman

# load_module NAME FROM: merge a module, after the modules it builds on.
load_module() {
	local name=$1 from=$2 path d i
	if bad_name "$name"; then die "$from: invalid module name \"$name\""; fi
	if [[ -n ${SEEN_MODULE[$name]+x} ]]; then return 0; fi # also stops cycles
	SEEN_MODULE[$name]=1
	path=$TEND_DIR/$name/$MODULE_FILE
	if [[ ! -f $path ]]; then
		names_in "*/$MODULE_FILE"
		die "$from: no module \"$name\" (modules there: $REPLY)"
	fi
	parse_conf "$path" "$MODULE_SECTIONS"
	# Copy before recursing: parse_conf reuses the F_* variables.
	local -a deps=("${F_MODULES[@]}") pkgs=("${F_PACKAGES[@]}") svcs=("${F_SERVICES[@]}")
	local -a usvcs=("${F_USER_SERVICES[@]}") vn=("${F_VAR_NAMES[@]}") vv=("${F_VAR_VALUES[@]}")
	local -a src=("${F_SRC[@]}") dest=("${F_DEST[@]}") where=("${F_WHERE[@]}") tpl=("${F_TPL[@]}")
	for d in "${deps[@]}"; do load_module "$d" "$path"; done
	MODULES+=("$name")
	PACKAGES+=("${pkgs[@]}")
	SERVICES+=("${svcs[@]}")
	USER_SERVICES+=("${usvcs[@]}")
	for i in "${!vn[@]}"; do VARS[${vn[i]}]=${vv[i]}; done
	for i in "${!src[@]}"; do
		MAP_MOD+=("$name")
		MAP_SRC+=("${src[i]}")
		MAP_DEST+=("${dest[i]}")
		MAP_WHERE+=("${where[i]}")
		MAP_TPL+=("${tpl[i]}")
	done
}

load_config() {
	local path=$TEND_DIR/$HOST.conf hosts i m
	if [[ ! -f $path ]]; then
		names_in "*.conf"
		hosts=$REPLY
		names_in "*/$MODULE_FILE"
		if [[ -z $hosts && -z $REPLY ]]; then
			die "no tend config in $TEND_DIR: create a module folder with a $MODULE_FILE and a <host>.conf there"
		elif [[ -z $hosts ]]; then
			die "no $HOST.conf in $TEND_DIR, and no other host files there yet"
		fi
		die "no $HOST.conf in $TEND_DIR (hosts there: $hosts)"
	fi
	VARS[hostname]=$HOST VARS[user]=$(id -un) VARS[home]=$HOME
	parse_conf "$path" "$HOST_SECTIONS"
	local -a hmods=("${F_MODULES[@]}") hpkgs=("${F_PACKAGES[@]}") hsvcs=("${F_SERVICES[@]}")
	local -a husvcs=("${F_USER_SERVICES[@]}") hvn=("${F_VAR_NAMES[@]}") hvv=("${F_VAR_VALUES[@]}")
	if [[ -n $F_PM ]]; then PM=$F_PM; fi
	for m in "${hmods[@]}"; do load_module "$m" "$path"; done
	PACKAGES+=("${hpkgs[@]}")
	SERVICES+=("${hsvcs[@]}")
	USER_SERVICES+=("${husvcs[@]}")
	for i in "${!hvn[@]}"; do VARS[${hvn[i]}]=${hvv[i]}; done # the host has the last word
	dedup PACKAGES
	dedup SERVICES
	dedup USER_SERVICES
	case $PM in
	pacman | paru | yay) ;;
	*) die "unsupported package_manager \"$PM\" (supported: pacman, paru, yay)" ;;
	esac
}

# ---- variables in text ------------------------------------------------------

VAR_RE='\{\{[[:space:]]*([A-Za-z_][A-Za-z0-9_-]*)[[:space:]]*\}\}'

# render TEXT: {{name}} -> value. Result in REPLY, unknown names in UNDEFINED.
# Values are inserted as they are and never scanned again.
render() {
	local rest=$1 out="" m name
	UNDEFINED=()
	while [[ $rest =~ $VAR_RE ]]; do
		m=${BASH_REMATCH[0]}
		name=${BASH_REMATCH[1]}
		out+=${rest%%"$m"*}
		if [[ -n ${VARS[$name]+x} ]]; then
			out+=${VARS[$name]}
		else
			out+=$m
			UNDEFINED+=("$name")
		fi
		rest=${rest#*"$m"}
	done
	REPLY=$out$rest
}

is_binary() { # contains a NUL byte
	[[ $(LC_ALL=C tr -d '\000' <"$1" | wc -c) -ne $(wc -c <"$1") ]]
}

# ---- files ------------------------------------------------------------------

declare -A DEST_SRC=() DEST_MOD=() DEST_OVR=() DEST_TMP=() DEST_MODE=() DEST_LINK=() DEST_STATE=()
DESTS=() NOTES=() UNDEF_REPORT=()

# add_file MODULE SRC DEST KIND: register one file and work out its state.
add_file() {
	local mod=$1 src=$2 dest=$3 kind=$4 content tmp mode cur
	if [[ -n ${DEST_MOD[$dest]+x} && ${DEST_MOD[$dest]} != "$mod" ]]; then
		DEST_OVR[$dest]=${DEST_MOD[$dest]}
	fi
	DEST_SRC[$dest]=$src
	DEST_MOD[$dest]=$mod
	# Reset by assignment: `unset 'arr[$key]'` would expand $ and [ in the key.
	DEST_LINK[$dest]="" DEST_TMP[$dest]=""

	if [[ -L $src ]]; then
		DEST_LINK[$dest]=$(readlink "$src")
		if [[ ! -e $dest && ! -L $dest ]]; then
			DEST_STATE[$dest]=new
		elif [[ -L $dest && $(readlink "$dest") == "${DEST_LINK[$dest]}" ]]; then
			DEST_STATE[$dest]=ok
		else
			DEST_STATE[$dest]=modified
		fi
		return 0
	fi

	tmp=$src # files, and binary templates, are installed as they are
	if [[ $kind == templates ]] && ! is_binary "$src"; then
		content=$(
			cat "$src"
			printf x
		) # the x protects trailing newlines from $(...)
		render "${content%x}"
		if ((${#UNDEFINED[@]})); then
			dedup UNDEFINED
			join_by "}}, {{" "${UNDEFINED[@]}"
			UNDEF_REPORT+=("${src#"$TEND_DIR"/}: {{$REPLY}}")
		fi
		tmp=$(mktemp "$WORK/f.XXXXXX")
		printf '%s' "$REPLY" >"$tmp"
	fi
	DEST_TMP[$dest]=$tmp
	mode=$(stat -c %a "$src")

	if [[ -d $dest && ! -L $dest ]]; then
		die "$dest is a directory but ${src#"$TEND_DIR"/} is a file"
	elif [[ ! -e $dest && ! -L $dest ]]; then
		DEST_STATE[$dest]=new
	elif [[ -L $dest || ! -f $dest ]]; then
		DEST_STATE[$dest]=modified # a symlink or similar: replace it
	else
		# Outside the home directory an existing file keeps its permissions
		# (think /etc/sudoers.d).
		cur=$(stat -c %a "$dest")
		if [[ $dest != "$HOME"/* ]]; then mode=$cur; fi
		if [[ ! -r $dest ]]; then
			DEST_STATE[$dest]=replace # needs root to compare
		elif cmp -s "$tmp" "$dest" && [[ $cur == "$mode" ]]; then
			DEST_STATE[$dest]=ok
		else
			DEST_STATE[$dest]=modified
		fi
	fi
	DEST_MODE[$dest]=$mode
}

plan_files() {
	local i mod src dest where dir top p sub e
	local -A mapped
	local last_mod=""
	for i in "${!MAP_SRC[@]}"; do
		mod=${MAP_MOD[i]} src=${MAP_SRC[i]} where=${MAP_WHERE[i]}
		dir=$TEND_DIR/$mod
		src=${src#./}
		src=${src%/}
		if [[ -z $src || $src == . || $src == /* || $src == .. || $src == ../* || $src == */../* ||
			$src == */.. || $src == "$MODULE_FILE" ]]; then
			die "$where: source \"${MAP_SRC[i]}\" must be a file or folder inside the module"
		fi
		render "${MAP_DEST[i]}"
		if ((${#UNDEFINED[@]})); then
			die "$where: unknown variable {{${UNDEFINED[0]}}} in destination \"${MAP_DEST[i]}\""
		fi
		dest=$REPLY
		if [[ $dest == "~" || $dest == "~/"* ]]; then dest=$HOME${dest:1}; fi
		[[ $dest == /* ]] || die "$where: destination \"${MAP_DEST[i]}\" must start with / or ~"
		dest=$(realpath -ms -- "$dest")
		if [[ ! -e $dir/$src && ! -L $dir/$src ]]; then
			die "$where: $src does not exist in $mod/"
		fi
		if [[ -d $dir/$src && ! -L $dir/$src ]]; then
			while IFS= read -r -d '' p; do
				sub=${p#"$dir/$src"/}
				add_file "$mod" "$p" "$dest/$sub" "${MAP_TPL[i]}"
			done < <(find "$dir/$src" \( -type f -o -type l \) ! -name .gitkeep -print0 | sort -z)
		else
			add_file "$mod" "$dir/$src" "$dest" "${MAP_TPL[i]}"
		fi
	done

	# Files that sit in a module folder but are mapped nowhere.
	for mod in "${MODULES[@]}"; do
		mapped=([$MODULE_FILE]=1 [.gitkeep]=1)
		for i in "${!MAP_SRC[@]}"; do
			if [[ ${MAP_MOD[i]} == "$mod" ]]; then
				top=${MAP_SRC[i]#./}
				mapped[${top%%/*}]=1
			fi
		done
		for p in "$TEND_DIR/$mod"/* "$TEND_DIR/$mod"/.[!.]*; do
			[[ -e $p || -L $p ]] || continue
			e=${p##*/}
			if [[ -z ${mapped[$e]+x} ]]; then
				NOTES+=("$mod/$e is not listed under files in $mod/$MODULE_FILE, so it is not applied")
			fi
		done
	done

	if ((${#UNDEF_REPORT[@]})); then
		printf 'tend: undefined variables in => templates (define them under variables in a module or the host):\n' >&2
		printf '  %s\n' "${UNDEF_REPORT[@]}" >&2
		exit 1
	fi
	if ((${#DEST_SRC[@]})); then
		mapfile -t DESTS < <(printf '%s\n' "${!DEST_SRC[@]}" | LC_ALL=C sort)
	fi
}

source_of() { # "(module)" or "(module, replaces other's)"
	if [[ -n ${DEST_OVR[$1]+x} ]]; then
		REPLY="${DEST_MOD[$1]}, replaces ${DEST_OVR[$1]}'s"
	else
		REPLY=${DEST_MOD[$1]}
	fi
}

# missing_dirs DEST: parents that do not exist yet, appended to CREATED_DIRS.
missing_dirs() {
	local d=${1%/*}
	while [[ -n $d && $d != / && ! -e $d && ! -L $d ]]; do
		CREATED_DIRS+=("$d")
		d=${d%/*}
	done
}

# can_write DEST: could we put the file there without root?
can_write() {
	local d=${1%/*}
	if [[ -e $1 && ! -w $1 ]]; then return 1; fi
	while [[ -n $d && ! -e $d ]]; do d=${d%/*}; done
	[[ -w ${d:-/} ]]
}

write_file() {
	local dest=$1
	missing_dirs "$dest"
	if [[ -n ${DEST_LINK[$dest]} ]]; then
		if can_write "$dest"; then
			mkdir -p "${dest%/*}"
			ln -sfn "${DEST_LINK[$dest]}" "$dest"
		else
			run "${SUDO[@]}" mkdir -p "${dest%/*}"
			run "${SUDO[@]}" ln -sfn "${DEST_LINK[$dest]}" "$dest"
		fi
	elif can_write "$dest"; then
		install -D -m "${DEST_MODE[$dest]}" "${DEST_TMP[$dest]}" "$dest"
	else
		run "${SUDO[@]}" install -D -m "${DEST_MODE[$dest]}" "${DEST_TMP[$dest]}" "$dest"
	fi
}

delete_path() { # delete_path rm|rmdir PATH
	if [[ -w ${2%/*} ]]; then
		if [[ $1 == rmdir ]]; then rmdir "$2"; else rm -f "$2"; fi
	elif [[ $1 == rmdir ]]; then
		run "${SUDO[@]}" rmdir "$2"
	else
		run "${SUDO[@]}" rm -f "$2"
	fi
}

# ---- state ------------------------------------------------------------------

read_state() { # read_state NAME ARRAYNAME
	local -n _out=$2
	_out=()
	if [[ -s $STATE_DIR/$1 ]]; then mapfile -t _out <"$STATE_DIR/$1"; fi
}

write_state() { # write_state NAME ITEMS...
	local name=$1
	shift
	if (($#)); then
		printf '%s\n' "$@" | LC_ALL=C sort -u >"$STATE_DIR/$name.tmp"
	else
		: >"$STATE_DIR/$name.tmp"
	fi
	mv -f "$STATE_DIR/$name.tmp" "$STATE_DIR/$name"
}

# Whatever was not removed stays tracked, so a later run still prunes it.
save_state() {
	local d
	local -a dirs=()
	mkdir -p "$STATE_DIR"
	write_state packages "${PACKAGES[@]}" "${LEFT_PKGS[@]}"
	write_state services "${SERVICES[@]}" "${LEFT_SVCS[@]}"
	write_state user_services "${USER_SERVICES[@]}" "${LEFT_USVCS[@]}"
	write_state files "${DESTS[@]}" "${LEFT_FILES[@]}"
	for d in "${T_DIRS[@]}"; do
		if [[ -d $d && -z ${GONE_DIRS[$d]+x} ]]; then dirs+=("$d"); fi
	done
	write_state dirs "${dirs[@]}" "${CREATED_DIRS[@]}"
}

# ---- packages ---------------------------------------------------------------

MISSING=() TO_EXPLICIT=() RM_PKGS=() PR_REMOVE=() PR_KEEP=() PR_PROTECTED=() PR_ORPHANS=()
PR_EXTRA=() PR_BLOCKED=()
PR_PREVIEW_FAILED=0
NEED_PM=0

# plan_prune: decide how the dropped packages (RM_PKGS) go, without changing
# anything. A package that something still installed depends on is kept and
# only demoted to "dependency"; protected packages are never removed.
plan_prune() {
	local -A want=() prot=() removable=() is_target=()
	local -a drop=() orphans=() cand=() rel=() targets=()
	local p out line name req changed full
	PR_REMOVE=() PR_KEEP=() PR_PROTECTED=() PR_ORPHANS=() PR_EXTRA=() PR_BLOCKED=()
	PR_PREVIEW_FAILED=0
	for p in "${PACKAGES[@]}"; do want[$p]=1; done
	for p in "${PROTECTED[@]}" "$PM"; do prot[$p]=1; done
	for p in "${RM_PKGS[@]}"; do
		if [[ -n ${prot[$p]+x} ]]; then PR_PROTECTED+=("$p"); else drop+=("$p"); fi
	done
	# Exits non-zero with no output when there are no orphans.
	out=$(pacman -Qdtq 2>/dev/null) || true
	for p in $out; do
		if [[ -z ${want[$p]+x} && -z ${prot[$p]+x} ]]; then orphans+=("$p"); fi
	done
	cand=("${drop[@]}" "${orphans[@]}")
	dedup cand
	if ((${#cand[@]} == 0)); then return 0; fi

	# "K name" for every package pacman knows, "R name requirer" per dependent.
	out=$(LC_ALL=C pacman -Qi "${cand[@]}" | awk '
		/^Name[ \t]*:/ { name = $3; field = "Name"; print "K", name; next }
		/^[^ \t][^:]*:/ {
			field = $0; sub(/[ \t]*:.*/, "", field)
			if (field == "Required By") {
				line = $0; sub(/^[^:]*:[ \t]*/, "", line)
				if (line != "None") { n = split(line, a, /[ \t]+/); for (i = 1; i <= n; i++) if (a[i] != "") print "R", name, a[i] }
			}
			next
		}
		/^[ \t]/ { if (field == "Required By") { n = split($0, a, /[ \t]+/); for (i = 1; i <= n; i++) if (a[i] != "") print "R", name, a[i] } }
	') || die "pacman -Qi failed"
	while read -r line name req; do
		case $line in
		K) removable[$name]=1 ;;
		R) rel+=("$name $req") ;;
		esac
	done <<<"$out"
	# A candidate stays removable only if all its dependents are going too.
	changed=1
	while ((changed)); do
		changed=0
		for line in "${rel[@]}"; do
			name=${line% *} req=${line#* }
			if [[ -n ${removable[$name]:-} && -z ${removable[$req]:-} ]]; then
				removable[$name]=""
				changed=1
			fi
		done
	done
	for p in "${drop[@]}"; do
		if [[ -n ${removable[$p]:-} ]]; then PR_REMOVE+=("$p"); else PR_KEEP+=("$p"); fi
	done
	targets=("${PR_REMOVE[@]}" "${PR_ORPHANS[@]}")
	dedup targets
	PR_ORPHANS=()
	for p in "${targets[@]}"; do is_target[$p]=1; done
	for p in "${orphans[@]}"; do
		if [[ -n ${removable[$p]:-} && " ${PR_REMOVE[*]} " != *" $p "* ]]; then PR_ORPHANS+=("$p"); fi
	done
	if ((${#targets[@]} == 0)); then return 0; fi

	# Ask pacman for the complete transaction, cascaded dependencies included.
	if ! full=$(pacman -Rns --print --print-format %n "${targets[@]}" 2>/dev/null); then
		PR_PREVIEW_FAILED=1
		return 0
	fi
	for p in $full; do
		if [[ -n ${prot[$p]+x} ]]; then
			PR_BLOCKED+=("$p")
		elif [[ -z ${is_target[$p]+x} && -z ${want[$p]+x} ]]; then
			PR_EXTRA+=("$p")
		fi
	done
}

plan_packages() {
	local -A installed=() explicit=()
	local -a tracked=()
	local out p
	read_state packages tracked
	local -A want=()
	for p in "${PACKAGES[@]}"; do want[$p]=1; done
	local -a stale=()
	for p in "${tracked[@]}"; do
		if [[ -z ${want[$p]+x} ]]; then stale+=("$p"); fi
	done
	if ((${#PACKAGES[@]} == 0 && ${#stale[@]} == 0)); then return 0; fi
	NEED_PM=1
	command -v "$PM" >/dev/null || die "package manager \"$PM\" is not installed here"
	command -v pacman >/dev/null || die "pacman is not installed here; this edition of tend is for Arch Linux"

	out=$(pacman -Qq) || die "pacman -Qq failed"
	# An empty list here would make every package look missing or removed.
	[[ -n $out ]] || die "pacman reported no installed packages; refusing to continue"
	for p in $out; do installed[$p]=1; done
	out=$(pacman -Qqe) || die "pacman -Qqe failed"
	for p in $out; do explicit[$p]=1; done

	for p in "${PACKAGES[@]}"; do
		if [[ -z ${installed[$p]+x} ]]; then
			MISSING+=("$p")
		elif [[ -z ${explicit[$p]+x} ]]; then
			TO_EXPLICIT+=("$p")
		fi
	done
	for p in "${stale[@]}"; do
		if [[ -n ${installed[$p]+x} ]]; then RM_PKGS+=("$p"); fi
	done
	plan_prune
}

prune_any() {
	((${#PR_REMOVE[@]} + ${#PR_KEEP[@]} + ${#PR_PROTECTED[@]} + ${#PR_ORPHANS[@]} > 0))
}

print_prune() {
	local p
	for p in "${PR_REMOVE[@]}"; do echo "  - package  $p"; done
	for p in "${PR_KEEP[@]}"; do
		echo "  ~ package  $p  (other packages still need it: kept, as a dependency)"
	done
	for p in "${PR_PROTECTED[@]}"; do
		echo "  ! package  $p  (protected: tend never removes it; do it by hand if you mean it)"
	done
	if ((${#PR_ORPHANS[@]})); then echo "  - orphaned dependencies: ${PR_ORPHANS[*]}"; fi
	if ((${#PR_EXTRA[@]})); then echo "  - dependencies nothing else needs: ${PR_EXTRA[*]}"; fi
	if ((${#PR_BLOCKED[@]})); then
		join_by ", " "${PR_BLOCKED[@]}"
		echo "  ! this would also remove protected $REPLY: no packages will be removed"
	fi
}

pm_cmd() { # pm_cmd FLAGS... -- PACKAGES...: install/remove through $PM
	local -a flags=()
	while [[ $1 != -- ]]; do
		flags+=("$1")
		shift
	done
	shift
	if ((YES)); then flags+=(--noconfirm); fi
	if [[ $PM == pacman ]]; then
		run "${SUDO[@]}" pacman "${flags[@]}" "$@"
	else
		run "$PM" "${flags[@]}" "$@" # AUR helpers call sudo themselves
	fi
}

exec_prune() {
	if ((${#PR_BLOCKED[@]})); then
		join_by ", " "${PR_BLOCKED[@]}"
		die "removing packages would also remove protected $REPLY; nothing removed"
	fi
	if ((PR_PREVIEW_FAILED && YES)); then
		die "could not check what the removal would take with it; rerun without --yes to review it in pacman"
	fi
	if ((${#PR_KEEP[@]})); then run "${SUDO[@]}" pacman -D --asdeps "${PR_KEEP[@]}"; fi
	local -a targets=("${PR_REMOVE[@]}" "${PR_ORPHANS[@]}")
	if ((${#targets[@]})); then pm_cmd -Rns -- "${targets[@]}"; fi
}

# ---- services ---------------------------------------------------------------

SVC_ENABLE=() USVC_ENABLE=() RM_SVCS=() RM_USVCS=()

svc_state() { # svc_state system|user UNIT: state in REPLY
	local -a cmd=(systemctl)
	if [[ $1 == user ]]; then cmd+=(--user); fi
	REPLY=$("${cmd[@]}" is-enabled "$2" 2>/dev/null) || true
	REPLY=${REPLY:-unknown}
}

svc_change() { # svc_change system|user enable|disable UNIT
	if [[ $1 == user ]]; then
		run systemctl --user "$2" --now "$3"
	else
		run "${SUDO[@]}" systemctl "$2" --now "$3"
	fi
}

# plan_services SCOPE WANTED_ARRAY ENABLE_ARRAY REMOVE_ARRAY STATE_NAME
plan_services() {
	local scope=$1 u
	local -n _wanted=$2 _enable=$3 _rm=$4
	local -a tracked=()
	local -A want=()
	read_state "$5" tracked
	if ((${#_wanted[@]} == 0 && ${#tracked[@]} == 0)); then return 0; fi
	command -v systemctl >/dev/null || die "services are managed but systemctl was not found"
	for u in "${_wanted[@]}"; do
		want[${u%.service}]=1
		svc_state "$scope" "$u"
		case $REPLY in
		enabled | enabled-runtime | static | alias | indirect | generated) ;;
		*) _enable+=("$u") ;;
		esac
	done
	for u in "${tracked[@]}"; do
		if [[ -n ${want[${u%.service}]+x} ]]; then continue; fi
		# Only units we can actually switch off; static or vanished units
		# just drop out of the state.
		svc_state "$scope" "$u"
		if [[ $REPLY == enabled || $REPLY == enabled-runtime ]]; then _rm+=("$u"); fi
	done
}

# ---- main -------------------------------------------------------------------

DRY=0 YES=0 PRUNE=1 HOST=""
for arg in "$@"; do
	case $arg in
	--dry-run | -dry-run) DRY=1 ;;
	--yes | -yes) YES=1 ;;
	--no-prune | -no-prune) PRUNE=0 ;;
	-h | --help | -help | help)
		usage
		exit 0
		;;
	-*) usage_error "flag provided but not defined: $arg" ;;
	*)
		if [[ -n $HOST ]]; then usage_error "expected one host, got: $HOST $arg"; fi
		HOST=$arg
		;;
	esac
done
if [[ -z $HOST ]]; then
	usage
	exit 0
fi
if bad_name "$HOST"; then usage_error "invalid host name \"$HOST\""; fi
if ((EUID == 0)) && [[ -n ${SUDO_USER:-} ]]; then
	die "run tend as your normal user; it calls sudo itself when needed"
fi

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

load_config
plan_packages
plan_services system SERVICES SVC_ENABLE RM_SVCS services
plan_services user USER_SERVICES USVC_ENABLE RM_USVCS user_services
plan_files

# Tracked files and directories that the config no longer provides.
T_FILES=() T_DIRS=() RM_FILES=() RM_DIRS=() CREATED_DIRS=()
declare -A GONE_DIRS=()
read_state files T_FILES
read_state dirs T_DIRS
for f in "${T_FILES[@]}"; do
	if [[ -z ${DEST_SRC[$f]+x} ]] && [[ -e $f || -L $f ]]; then RM_FILES+=("$f"); fi
done
# Directories tend created, deepest first, that hold no managed file any more
# and nothing else either (files about to be deleted do not count).
if ((${#T_DIRS[@]})); then
	declare -A going=()
	for f in "${RM_FILES[@]}"; do going[$f]=1; done
	while IFS= read -r d; do
		[[ -d $d ]] || continue
		busy=0
		for f in "${DESTS[@]}"; do
			if [[ $f == "$d"/* ]]; then busy=1 && break; fi
		done
		if ((!busy)); then
			while IFS= read -r -d '' e; do
				if [[ -z ${going[$e]+x} ]]; then busy=1 && break; fi
			done < <(find "$d" -mindepth 1 -maxdepth 1 -print0)
		fi
		if ((!busy)); then
			RM_DIRS+=("$d")
			going[$d]=1 # lets an emptied parent qualify too
		fi
	done < <(printf '%s\n' "${T_DIRS[@]}" | awk '{ print length($0) "\t" $0 }' | sort -rn | cut -f2-)
fi

join_by ", " "${MODULES[@]}"
printf '%s  ·  host %s (%s)  ·  %s\n\n' "$TEND_DIR" "$HOST" "${REPLY:+modules: }${REPLY:-no modules}" "$PM"

rm_svcs=$((${#RM_SVCS[@]} + ${#RM_USVCS[@]}))
removals=$((rm_svcs + ${#RM_FILES[@]} + ${#RM_DIRS[@]}))
if prune_any; then removals=$((removals + 1)); fi

if ((removals)); then
	if ((PRUNE)); then
		echo "No longer in the config, will be removed:"
	else
		echo "No longer in the config, kept because of --no-prune:"
	fi
	for u in "${RM_SVCS[@]}"; do echo "  - service  $u"; done
	for u in "${RM_USVCS[@]}"; do echo "  - user service  $u"; done
	for f in "${RM_FILES[@]}"; do echo "  - file     $f"; done
	for d in "${RM_DIRS[@]}"; do echo "  - dir      $d  (empty)"; done
	print_prune
	echo
	# pacman asks for itself; services and files have no other safety net.
	if ((PRUNE && !DRY && !YES && rm_svcs + ${#RM_FILES[@]} > 0)); then
		confirm "Disable these services / delete these files?" ||
			die "aborted, nothing was changed (use --no-prune to apply without removing)"
	fi
fi

FAILED=()
LEFT_PKGS=("${RM_PKGS[@]}") LEFT_SVCS=("${RM_SVCS[@]}") LEFT_USVCS=("${RM_USVCS[@]}")
LEFT_FILES=("${RM_FILES[@]}")
if ((!DRY)); then
	trap 'save_state; rm -rf "$WORK"' EXIT
fi

# A wanted package that is only installed as a dependency would look like an
# orphan to the cleanup below, so claim it first.
if ((${#TO_EXPLICIT[@]})); then
	echo "Marking as explicitly installed"
	run "${SUDO[@]}" pacman -D --asexplicit "${TO_EXPLICIT[@]}"
	if ((PRUNE && !DRY)); then plan_prune; fi
fi

# Removals first: services before the packages that ship their units.
if ((PRUNE && removals)); then
	echo "Removing"
	LEFT_SVCS=() LEFT_USVCS=() LEFT_FILES=()
	for u in "${RM_SVCS[@]}"; do
		svc_change system disable "$u" || {
			FAILED+=("$u")
			LEFT_SVCS+=("$u")
		}
	done
	for u in "${RM_USVCS[@]}"; do
		svc_change user disable "$u" || {
			FAILED+=("$u")
			LEFT_USVCS+=("$u")
		}
	done
	for f in "${RM_FILES[@]}"; do
		if ((DRY)); then
			echo "  would delete: $f"
		elif delete_path rm "$f"; then
			echo "  deleted   $f"
		else
			echo "  FAILED    $f"
			FAILED+=("$f")
			LEFT_FILES+=("$f")
		fi
	done
	for d in "${RM_DIRS[@]}"; do
		if ((DRY)); then
			echo "  would remove empty directory: $d"
		elif delete_path rmdir "$d"; then
			GONE_DIRS[$d]=1
			echo "  removed   $d/"
		else
			echo "  FAILED    $d" # not fatal; stays tracked and is retried
		fi
	done
	if prune_any; then
		exec_prune
		LEFT_PKGS=()
	fi
fi

echo "Packages"
if ((${#MISSING[@]} == 0)); then
	echo "  ${#PACKAGES[@]} configured, all installed"
else
	pm_cmd -S --needed -- "${MISSING[@]}"
fi

echo "Files"
changed=0
for f in "${DESTS[@]}"; do
	state=${DEST_STATE[$f]}
	if [[ $state == ok ]]; then continue; fi
	changed=$((changed + 1))
	source_of "$f"
	if ((DRY)); then
		echo "  would write ($state): $f  ($REPLY)"
	elif write_file "$f"; then
		printf '  %-9s %s  (%s)\n' "$state" "$f" "$REPLY"
	else
		echo "  FAILED    $f"
		FAILED+=("$f")
	fi
done
if ((changed == 0)); then echo "  ${#DESTS[@]} tracked, all up to date"; fi
for n in "${NOTES[@]}"; do echo "  note: $n"; done

echo "Services"
for u in "${SVC_ENABLE[@]}"; do svc_change system enable "$u" || FAILED+=("$u"); done
for u in "${USVC_ENABLE[@]}"; do svc_change user enable "$u" || FAILED+=("$u"); done
if ((${#SVC_ENABLE[@]} + ${#USVC_ENABLE[@]} == 0)); then
	echo "  $((${#SERVICES[@]} + ${#USER_SERVICES[@]})) configured, all enabled"
fi

if ((${#FAILED[@]})); then
	join_by ", " "${FAILED[@]}"
	die "finished with failures: $REPLY"
fi
if ((DRY)); then printf '\nDry run: nothing was changed.\n'; fi
