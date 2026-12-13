#!/bin/sh
# A stand-in for docker, podman or nerdctl whose containers belong to a daemon:
# a container outlives the client that started it, as theirs do.
#
#   STUB_STATE        directory holding argv (one line per call), one
#                     running.<name> file per running container and one
#                     exited.<name> per exited one not yet removed, each
#                     holding its --label values, one per line
#   STUB_TICKS        50 ms ticks a container runs before exiting 0 by itself;
#                     unset or 0 runs it until it is killed
#   STUB_PULL_SECONDS how long a pull takes; an image is present unless
#                     STUB_IMAGE_ABSENT is 1
#   STUB_DAEMON_DOWN  when 1, kill and rm fail as they do with no daemon
#   STUB_IMAGE_USER   what `image inspect --format {{.Config.User}}` prints
#   STUB_SECURITY_OPTIONS what `info --format {{.SecurityOptions}}` prints
#   STUB_HEARTBEAT    "once" prints heartbeat_seq=1 and then never again (a
#                     hung runner); "tick" prints an advancing one every tick
#   STUB_STDERR       a line the runner writes to stderr as it starts
#   STUB_EXIT         the code a container exits with after STUB_TICKS (0)
#   STUB_OOM_KILLED   what `inspect --format {{.State.OOMKilled}}` prints;
#                     unset makes inspect fail
state=${STUB_STATE:?}
printf '%s\n' "$*" >>"$state/argv"

case "$1" in
run)
	name=
	labels=
	prev=
	window=
	for a in "$@"; do
		if [ "$prev" = --name ]; then name=$a; fi
		if [ "$prev" = --label ]; then labels="$labels$a
"; fi
		case "$a" in BURNIN_DURATION_SECONDS=*) window=${a#BURNIN_DURATION_SECONDS=} ;; esac
		prev=$a
	done
	printf '%s' "$labels" >"$state/running.$name"
	# The client relays SIGTERM to the container's PID 1, which has no handler
	# and drops it, so the client stays attached and the container runs on.
	trap '' TERM INT
	n=0
	if [ -n "${STUB_STDERR:-}" ]; then echo "$STUB_STDERR" >&2; fi
	if [ "${STUB_HEARTBEAT:-}" = once ]; then echo heartbeat_seq=1; fi
	while [ -f "$state/running.$name" ]; do
		if [ "${STUB_HEARTBEAT:-}" = tick ]; then echo "heartbeat_seq=$n"; fi
		if [ "${STUB_TICKS:-0}" -gt 0 ] && [ "$n" -ge "$STUB_TICKS" ]; then
			# No --rm: the exited container stays until it is removed.
			mv "$state/running.$name" "$state/exited.$name"
			echo tflops=101
			# A soak's implicit floor reads the window the runner says it ran.
			if [ -n "$window" ]; then echo "elapsedS=$window"; fi
			exit "${STUB_EXIT:-0}"
		fi
		n=$((n + 1))
		sleep 0.05 >/dev/null 2>&1
	done
	exit 137
	;;
kill | rm)
	if [ "${STUB_DAEMON_DOWN:-}" = 1 ]; then
		echo "Cannot connect to the container daemon. Is it running?" >&2
		exit 1
	fi
	eval "name=\${$#}"
	if [ "$1 $2" = "rm $name" ] && [ -f "$state/running.$name" ]; then
		echo "Error response from daemon: cannot remove container $name: container is running" >&2
		exit 1
	fi
	if [ -f "$state/running.$name" ] || [ -f "$state/exited.$name" ]; then
		rm -f "$state/running.$name" "$state/exited.$name"
		echo "$name"
		exit 0
	fi
	echo "Error response from daemon: No such container: $name" >&2
	# docker's rm --force exits 0 for a container that is already gone.
	if [ "$1" = rm ]; then exit 0; fi
	exit 1
	;;
inspect)
	case "$3" in *Config.Labels*)
		# ListExited's form: the run label, a tab, the session-lock label.
		eval "name=\${$#}"
		f="$state/exited.$name"
		[ -f "$f" ] || f="$state/running.$name"
		if [ ! -f "$f" ]; then
			echo "Error: No such object: $name" >&2
			exit 1
		fi
		run=$(sed -n 's|^[^=]*/run=||p' "$f")
		lock=$(sed -n 's|^[^=]*/session-lock=||p' "$f")
		printf '%s\t%s\n' "$run" "$lock"
		exit 0
		;;
	esac
	if [ -z "${STUB_OOM_KILLED+set}" ]; then
		echo "Error: inspect not supported" >&2
		exit 1
	fi
	echo "$STUB_OOM_KILLED"
	exit 0
	;;
image)
	if [ "${STUB_IMAGE_ABSENT:-}" = 1 ]; then exit 1; fi
	# `image inspect --format {{.Config.User}}` prints the image's USER.
	if [ "$2" = inspect ] && [ "$3" = --format ]; then echo "${STUB_IMAGE_USER:-}"; fi
	exit 0
	;;
info)
	# `info --format {{.SecurityOptions}}`: a rootful daemon unless told.
	echo "${STUB_SECURITY_OPTIONS:-[name=seccomp,profile=builtin]}"
	exit 0
	;;
pull)
	sleep "${STUB_PULL_SECONDS:-0}" >/dev/null 2>&1
	exit 0
	;;
ps)
	# The forms ListRun and ListExited use: --all, --filter label=KEY=VALUE or
	# label=KEY, optionally --filter status=exited, and --format {{.Names}}.
	want=
	states="running exited"
	prev=
	for a in "$@"; do
		if [ "$prev" = --filter ]; then
			case "$a" in
			label=*) want=${a#label=} ;;
			status=exited) states=exited ;;
			esac
		fi
		prev=$a
	done
	for st in $states; do
		for f in "$state/$st".*; do
			[ -f "$f" ] || continue
			case "$want" in
			*=*) grep -qxF "$want" "$f" || continue ;;
			*) grep -q "^$want=" "$f" || continue ;;
			esac
			echo "${f##*/"$st".}"
		done
	done
	exit 0
	;;
esac
echo "stub runtime: unexpected call: $*" >&2
exit 2
