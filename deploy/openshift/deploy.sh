#!/bin/sh
# make deploy: apply an overlay of deploy/openshift with oc, after making the
# registry front's two Secrets in its namespace where they are missing. No
# manifest holds them, and without them the front's pods stay Pending; make
# undeploy deletes them with the rest (docs/openshift.md).
#
#   deploy.sh <overlay>
#
# The namespace is the one the overlay names. A Secret that is there is never
# replaced:
#
#   fleetreg-signing-key  made of 32 random bytes
#   fleetreg-upstream     made of the file UPSTREAM_CREDENTIALS, or else with
#                         no upstream registry, enough for public images
#
# Everything is checked before anything is made, so a refusal changes
# nothing. DRY_RUN=1 sends every create and the apply as a server-side dry
# run.
set -eu

die() {
	echo "$*" >&2
	exit 1
}

[ $# -eq 1 ] || die "usage: deploy.sh <overlay>"
overlay=$1
upstream_file=${UPSTREAM_CREDENTIALS:-}
dry_run=
[ "${DRY_RUN:-}" = 1 ] && dry_run=--dry-run=server

command -v oc >/dev/null || die "oc is not on PATH: the deployment is applied with oc"

rendered=$(oc kustomize "$overlay") ||
	die "oc kustomize $overlay failed: is it a copy of deploy/openshift/overlays/example?"
ns=$(printf '%s\n' "$rendered" |
	oc create --dry-run=client -f - -o jsonpath='{.metadata.namespace}{"\n"}' | sort -u)
[ -n "$ns" ] && [ "$(printf '%s\n' "$ns" | wc -l)" -eq 1 ] ||
	die "the overlay $overlay does not name one namespace for all its objects: set its namespace"
oc get project "$ns" -o name >/dev/null ||
	die "oc cannot see the project $ns: is oc logged in to the cluster, and does the namespace exist?"

# has_secret <name>: whether the namespace holds the Secret.
has_secret() {
	[ -n "$(oc get secret "$1" -n "$ns" --ignore-not-found -o name)" ]
}

# secret_has_key <name> <jsonpath key>: whether the Secret holds the key,
# which the front's pods mount by name.
secret_has_key() {
	[ -n "$(oc get secret "$1" -n "$ns" -o jsonpath="{.data.$2}")" ]
}

make_signing_key=
if has_secret fleetreg-signing-key; then
	secret_has_key fleetreg-signing-key key ||
		die "fleetreg-signing-key in $ns has no key 'key', which the front reads: delete it, and make deploy makes it anew"
else
	make_signing_key=1
fi

make_upstream=
if has_secret fleetreg-upstream; then
	[ -z "$upstream_file" ] ||
		die "fleetreg-upstream is in $ns already, and make deploy never replaces it: leave UPSTREAM_CREDENTIALS out, or replace the Secret as docs/registry.md#on-openshift shows"
	secret_has_key fleetreg-upstream 'credentials\.json' ||
		die "fleetreg-upstream in $ns has no key 'credentials.json', which the front reads: delete it, and make deploy makes it anew"
else
	[ -z "$upstream_file" ] || [ -r "$upstream_file" ] ||
		die "UPSTREAM_CREDENTIALS names $upstream_file, which cannot be read"
	make_upstream=1
fi

if [ -n "$make_signing_key" ]; then
	# Given on stdin, so that the key is written to no file.
	key=$(head -c 32 /dev/urandom | base64 | tr -d '\n')
	printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: fleetreg-signing-key\n  namespace: %s\ntype: Opaque\ndata:\n  key: %s\n' \
		"$ns" "$key" | oc create -f - $dry_run
	echo "fleetreg-signing-key holds a new signing key of 32 random bytes"
fi

if [ -n "$make_upstream" ]; then
	if [ -n "$upstream_file" ]; then
		oc create secret generic fleetreg-upstream -n "$ns" --from-file=credentials.json="$upstream_file" $dry_run
	else
		oc create secret generic fleetreg-upstream -n "$ns" --from-literal=credentials.json='{"registries": {}}' $dry_run
		echo "fleetreg-upstream names no upstream registry: the front pulls public images only (UPSTREAM_CREDENTIALS=<file> gives it credentials)"
	fi
fi

oc apply -k "$overlay" $dry_run
