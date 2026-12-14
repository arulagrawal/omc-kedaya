# usage: source omc.sh a|b ; then O GET /api/v1/...
S=$1; set -a; source /tmp/kd-e2e/stack-$S/.env; set +a
case $S in a) OMC=http://127.0.0.1:28080; CPA=http://127.0.0.1:28317;; b) OMC=http://127.0.0.1:28081; CPA=http://127.0.0.1:28318;; esac
JAR=/tmp/kd-e2e/secrets/jar-$S
omc_login(){ python3 -c "import json,os;print(json.dumps({'password':os.environ['CPA_MANAGEMENT_KEY']}))" | CPA_MANAGEMENT_KEY=$CPA_MANAGEMENT_KEY curl -s -c $JAR -H 'Content-Type: application/json' -H "Origin: $OMC" $OMC/api/auth/login --data @- -o /dev/null -w 'login %{http_code}\n'; }
O(){ local m=$1 p=$2; shift 2; curl -s -b $JAR -H "Origin: $OMC" -H 'Content-Type: application/json' -X $m "$OMC$p" "$@"; }
K(){ curl -s -H "Authorization: Bearer $CPA_MANAGEMENT_KEY" -H 'Content-Type: application/json' "$CPA/v0/management/kedaya$1" ${2:+-d "$2"}; }
