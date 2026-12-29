# Shared helpers for the restore scripts. The restore parameters and the source claim's
# spec.resourceRef and status are controlled by the user, but the jobs run with cluster
# wide access to secrets. So the source has to be verified before anything is copied.

# reject_unsafe_arg <value> fails if the value is empty or if kubectl would parse it as a flag.
reject_unsafe_arg() {
    case "$1" in
    "" | -*)
        echo "invalid restore parameter or reference: '$1'" >&2
        return 1
        ;;
    esac
}

# resolve_source_composite <claim resource> <claim name> prints the name of the claim's composite.
# It fails if the composite isn't bound to exactly that claim. Users can't write to composites,
# which makes their claimRef trustworthy, in contrast to the claim's resourceRef.
resolve_source_composite() {
    reject_unsafe_arg "$2" || return 1
    source_claim=$(kubectl -n "${CLAIM_NAMESPACE}" get "$1" "$2" -ojson) || return 1
    source_composite=$(printf '%s' "${source_claim}" | jq -r '.spec.resourceRef.name // ""') || return 1
    reject_unsafe_arg "${source_composite}" || return 1

    composite_json=$(kubectl get "x$1" "${source_composite}" -ojson) || return 1
    if ! printf '%s' "${composite_json}" | jq -e --arg ns "${CLAIM_NAMESPACE}" --arg name "$2" \
        '.spec.claimRef.namespace == $ns and .spec.claimRef.name == $name' >/dev/null; then
        echo "composite ${source_composite} is not bound to claim ${CLAIM_NAMESPACE}/$2, refusing to restore" >&2
        return 1
    fi

    printf '%s\n' "${source_composite}"
}

# resolve_source_postgresql <claim type> <claim name> prints the name of the source's XVSHNPostgreSQL.
# The claim type is empty for standalone instances, or the kind of the composite which contains
# the PostgreSQL instance.
resolve_source_postgresql() {
    case "$1" in
    "")
        resolve_source_composite vshnpostgresqls.vshn.appcat.vshn.io "$2"
        ;;
    XVSHNKeycloak)
        parent_composite=$(resolve_source_composite vshnkeycloaks.vshn.appcat.vshn.io "$2") || return 1
        parent_json=$(kubectl get xvshnkeycloaks.vshn.appcat.vshn.io "${parent_composite}" -ojson) || return 1
        nested_composite=$(printf '%s' "${parent_json}" | jq -r 'first(.spec.resourceRefs[] | select(.kind == "XVSHNPostgreSQL") | .name) // ""') || return 1
        reject_unsafe_arg "${nested_composite}" || return 1
        printf '%s\n' "${nested_composite}"
        ;;
    *)
        echo "unsupported claim type: '$1'" >&2
        return 1
        ;;
    esac
}

