#!/bin/sh
# entrypoint.sh — translate environment variables into rd450x-console
# "kvm" flags, then exec the server.
#
# Each variable below maps to the flag of the same meaning (see
# `rd450x-console kvm -h`). A variable that is unset or empty contributes
# no flag, so built-in defaults and set-vs-unset semantics (notably
# -legacy-validate) are preserved. Variables that ARE set are emitted
# before any arguments given to `docker run`, and Go's flag package lets
# the last occurrence of a flag win — so explicit arguments always
# override the environment.
#
# IPMI_PASSWORD is deliberately not translated: the program reads it
# from the environment itself.

n=$#

[ -n "${IPMI_HOST:-}" ]         && set -- "$@" -host "$IPMI_HOST"
[ -n "${IPMI_USER:-}" ]         && set -- "$@" -user "$IPMI_USER"
[ -n "${KVM_PORT:-}" ]          && set -- "$@" -port "$KVM_PORT"
[ -n "${KVM_TLS:-}" ]           && set -- "$@" -tls="$KVM_TLS"
[ -n "${KVM_LISTEN:-}" ]        && set -- "$@" -listen "$KVM_LISTEN"
[ -n "${KVM_JNLP:-}" ]          && set -- "$@" -jnlp "$KVM_JNLP"
[ -n "${KVM_PROXY:-}" ]         && set -- "$@" -proxy "$KVM_PROXY"
[ -n "${KVM_SINGLEPORT:-}" ]    && set -- "$@" -singleport "$KVM_SINGLEPORT"
[ -n "${KVM_POWER:-}" ]         && set -- "$@" -power "$KVM_POWER"
[ -n "${KVM_NO_BROWSER:-}" ]    && set -- "$@" -no-browser="$KVM_NO_BROWSER"
[ -n "${KVM_LEGACY_VALIDATE:-}" ] && set -- "$@" -legacy-validate="$KVM_LEGACY_VALIDATE"

# "$@" is now: user args..., env flags... Rotate the n user args to the
# end so they are parsed last and win over the environment.
i=0
while [ "$i" -lt "$n" ]; do
    set -- "$@" "$1"
    shift
    i=$((i + 1))
done

exec /rd450x-console kvm "$@"
