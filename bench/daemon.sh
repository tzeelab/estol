# Sourced by the bench scripts. It does two things.
#
# 1. AB, the estol binary: default ./estol (what `go build -o estol .` makes in the repository root), made absolute
#    here so a script may cd into another directory and still find it.
# 2. The docker daemon: estol and plain docker must talk to the same one. estol prefers the docker_host of
#    ~/.config/estol/config.json (or the old ~/.config/agentbed/config.json) to a DOCKER_HOST in the environment, and plain
#    docker only reads DOCKER_HOST. So the daemon is decided here: ESTOL_DOCKER_HOST (or the old AGENTBED_DOCKER_HOST),
#    else DOCKER_HOST, else the config file's. Without any of them the scripts use the current docker context.
#
# The docker labels, container names and image names estol makes still start with "agentbed" (stored names, kept on
# purpose); the scripts filter on those names.
AB=${AB:-./estol}
case $AB in
  */*) if _d=$(cd "$(dirname "$AB")" 2>/dev/null && pwd); then AB=$_d/$(basename "$AB"); fi; unset _d ;;
esac
export AB
_dh=${ESTOL_DOCKER_HOST:-${AGENTBED_DOCKER_HOST:-${DOCKER_HOST:-$(python3 -c 'import json,os
p=os.environ.get("ESTOL_CONFIG") or os.environ.get("AGENTBED_CONFIG")
if not p:
    c=[os.path.expanduser(x) for x in ("~/.config/estol/config.json","~/.config/agentbed/config.json")]
    p=next((x for x in c if os.path.exists(x)),c[0])
print(os.path.expandvars(json.load(open(p)).get("docker_host","")))' 2>/dev/null)}}}
if [ -n "$_dh" ]; then export ESTOL_DOCKER_HOST=$_dh AGENTBED_DOCKER_HOST=$_dh DOCKER_HOST=$_dh; unset ESTOL_CONTEXT AGENTBED_CONTEXT DOCKER_CONTEXT; fi
unset _dh
