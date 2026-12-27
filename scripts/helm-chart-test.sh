#!/usr/bin/env bash
set -euo pipefail

# Chart tests for service.opsPort / service.metricsPort (issue #310),
# persistence (issue #374), and the memory limit, GOMEMLIMIT and the startup
# probe (issues #403, #482).
#
# Every row renders the chart and asserts the rendered port, the injected
# BLOGFLOW_SERVER_OPS_PORT entry, the content and theme volumes, the memory
# settings, or the refusal message. The last rows read the same settings from
# examples/k8s and docker-compose.yml, and the settings of deploy/azure (issues #431,
# #475, #490). Run it from the repository root.
# Error rows check both the exit code and the message text: a chart that
# stops rendering for the wrong reason would otherwise pass.
#
#   bash scripts/helm-chart-test.sh [chart-dir]

CHART="${1:-deploy/helm/blogflow}"

PASS=0
FAIL=0
# The exact number of assertions this file makes. The closing guard fails the run if
# fewer ran, so a row cannot pass by skipping its checks.
EXPECTED_CHECKS=178
OUT=""
RC=0

render() { # render prints the chart, keeping the output for the checks
	OUT=$(helm template blogflow "$CHART" "$@" 2>&1) || RC=$?
	return 0
}

ok() {
	PASS=$((PASS + 1))
	echo "  PASS  $1"
}

bad() {
	FAIL=$((FAIL + 1))
	echo "  FAIL  $1"
	echo "        $2"
}

check_value() { # actual, want, label
	if [ "$1" = "$2" ]; then
		ok "$3"
	else
		bad "$3" "want \"$2\", got \"$1\""
	fi
}

check_absent() { # actual count, label
	if [ "$1" = "0" ]; then
		ok "$2"
	else
		bad "$2" "found $1"
	fi
}

expect_render() { # name, then helm args
	local name="$1"
	shift
	RC=0
	render "$@"
	if [ "$RC" -ne 0 ]; then
		bad "$name" "expected the chart to render, got exit $RC: $OUT"
		return 1
	fi
	ok "$name"
}

expect_error() { # name, expected message substring, then helm args
	local name="$1"
	local want="$2"
	shift 2
	RC=0
	render "$@"
	if [ "$RC" -eq 0 ]; then
		bad "$name" "expected the chart to refuse, but it rendered"
		return 0
	fi
	case "$OUT" in
	*"$want"*) ok "$name (exit $RC, message matched)" ;;
	*) bad "$name" "message does not contain '$want': $OUT" ;;
	esac
	return 0
}

count() { printf '%s\n' "$OUT" | grep -c -- "$1" || true; }

# How many times a line matching $2 comes directly after a line matching $1.
follows() { printf '%s\n' "$OUT" | grep -A1 -e "$1" | grep -c -e "$2" || true; }

echo "chart: $CHART"
echo "--------------------------------------------------------------------------"

# 1. No ops port, no env: nothing is injected and the Service has no metrics port.
if expect_render "row 1: no ops port and no env renders"; then
	check_absent "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "row 1: no injection"
	check_absent "$(count 'targetPort: metrics')" "row 1: no metrics port in the Service"
fi

# 2. No ops port, but env names the variable: unchanged from today, no Service port.
if expect_render "row 2a: env sets BLOGFLOW_SERVER_OPS_PORT, no ops port, renders" \
	--set 'env[0].name=BLOGFLOW_SERVER_OPS_PORT' --set 'env[0].value=9090'; then
	check_value "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "1" "row 2a: the env entry appears once"
	check_absent "$(count 'targetPort: metrics')" "row 2a: no metrics port in the Service"
fi
if expect_render "row 2b: env sets the deprecated name from a ConfigMap, no ops port, renders" \
	--set 'env[0].name=BLOGFLOW_SERVER_METRICS_PORT' --set 'env[0].valueFrom.configMapKeyRef.name=cfg' --set 'env[0].valueFrom.configMapKeyRef.key=port'; then
	check_absent "$(count 'targetPort: metrics')" "row 2b: no metrics port in the Service"
fi

# 3. service.opsPort: inject once, publish the container and Service port.
if expect_render "row 3: service.opsPort=9090 renders" --set service.opsPort=9090; then
	check_value "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "1" "row 3: injected once"
	check_value "$(printf '%s\n' "$OUT" | grep -A1 'name: BLOGFLOW_SERVER_OPS_PORT' | grep -c 'value: "9090"')" "1" 'row 3: value "9090"' 
	check_value "$(count 'containerPort: 9090')" "1" "row 3: container port 9090"
	check_value "$(count '  - port: 9090')" "1" "row 3: Service port 9090"
	check_value "$(follows '  - port: 8080' 'targetPort: http')" "1" "row 3: the site Service port 8080 still goes to the http port"
	check_value "$(follows '- port: 9090' 'targetPort: metrics')" "1" "row 3: Service port 9090 goes to the metrics port"
	check_value "$(follows '- name: metrics' 'containerPort: 9090')" "1" "row 3: the metrics port is container port 9090"
fi

# 4. The deprecated alias behaves the same, and always injects the current name.
if expect_render "row 4: service.metricsPort=9090 renders" --set service.metricsPort=9090; then
	check_value "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "1" "row 4: injects BLOGFLOW_SERVER_OPS_PORT"
	check_absent "$(count 'name: BLOGFLOW_SERVER_METRICS_PORT')" "row 4: never injects the deprecated name"
	check_value "$(count '  - port: 9090')" "1" "row 4: Service port 9090"
	check_value "$(follows '- port: 9090' 'targetPort: metrics')" "1" "row 4: Service port 9090 goes to the metrics port"
	check_value "$(follows '- name: metrics' 'containerPort: 9090')" "1" "row 4: the metrics port is container port 9090"
	check_value "$(follows 'name: BLOGFLOW_SERVER_OPS_PORT' 'value: "9090"')" "1" 'row 4: value "9090"'
fi

# 5. opsPort wins over metricsPort, exactly as blogflow.opsPort documents.
if expect_render "row 5: opsPort=9090 and metricsPort=9191 renders" --set service.opsPort=9090 --set service.metricsPort=9191; then
	check_value "$(count 'containerPort: 9090')" "1" "row 5: container port 9090"
	check_absent "$(count 'containerPort: 9191')" "row 5: the deprecated port is not published"
	check_value "$(count '  - port: 9090')" "1" "row 5: Service port 9090"
	check_value "$(printf '%s\n' "$OUT" | grep -A1 'name: BLOGFLOW_SERVER_OPS_PORT' | grep -c 'value: "9090"')" "1" 'row 5: injected value "9090"'
	check_value "$(follows '- port: 9090' 'targetPort: metrics')" "1" "row 5: Service port 9090 goes to the metrics port"
	check_value "$(follows '- name: metrics' 'containerPort: 9090')" "1" "row 5: the metrics port is container port 9090"
fi

# 6. env already sets the same value: no injection, no duplicate entry.
if expect_render 'row 6: opsPort=9090 with env BLOGFLOW_SERVER_OPS_PORT="9090" renders' \
	--set service.opsPort=9090 --set 'env[0].name=BLOGFLOW_SERVER_OPS_PORT' --set 'env[0].value=9090'; then
	check_value "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "1" "row 6: one entry, no injection"
	check_value "$(count '  - port: 9090')" "1" "row 6: Service port 9090"
fi

# 7. env uses the deprecated name with the same value.
if expect_render 'row 7: opsPort=9090 with env BLOGFLOW_SERVER_METRICS_PORT="9090" renders' \
	--set service.opsPort=9090 --set 'env[0].name=BLOGFLOW_SERVER_METRICS_PORT' --set 'env[0].value=9090'; then
	check_absent "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "row 7: no injection"
	check_value "$(count '  - port: 9090')" "1" "row 7: Service port 9090"
fi

# 8. env disagrees: refuse rather than publish a port BlogFlow does not listen on.
for value in 9091 0 ""; do
	expect_error "row 8: opsPort=9090 with env BLOGFLOW_SERVER_OPS_PORT=\"$value\" is refused" \
		"Use the same port in both, or remove the env entry." \
		--set service.opsPort=9090 --set 'env[0].name=BLOGFLOW_SERVER_OPS_PORT' --set "env[0].value=$value"
done

# 9. The same, through the deprecated name.
expect_error 'row 9: opsPort=9090 with env BLOGFLOW_SERVER_METRICS_PORT="9091" is refused' \
	"Use the same port in both, or remove the env entry." \
	--set service.opsPort=9090 --set 'env[0].name=BLOGFLOW_SERVER_METRICS_PORT' --set 'env[0].value=9091'

# 10. A valueFrom entry is trusted: the chart cannot read it, so it must not refuse
# and must not inject a second entry.
if expect_render "row 10a: opsPort=9090 with the port from a Secret renders" --set service.opsPort=9090 \
	--set 'env[0].name=BLOGFLOW_SERVER_OPS_PORT' --set 'env[0].valueFrom.secretKeyRef.name=s' --set 'env[0].valueFrom.secretKeyRef.key=k'; then
	check_value "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "1" "row 10a: no injection"
	check_value "$(count '  - port: 9090')" "1" "row 10a: Service port 9090"
fi
if expect_render "row 10b: opsPort=9090 with the port from a ConfigMap renders" --set service.opsPort=9090 \
	--set 'env[0].name=BLOGFLOW_SERVER_METRICS_PORT' --set 'env[0].valueFrom.configMapKeyRef.name=c' --set 'env[0].valueFrom.configMapKeyRef.key=k'; then
	check_absent "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "row 10b: no injection"
	check_value "$(count '  - port: 9090')" "1" "row 10b: Service port 9090"
fi

# 11. 8080 is the site port: BlogFlow cannot serve metrics there.
expect_error "row 11a: service.opsPort=8080 is refused" "must not be 8080" --set service.opsPort=8080
expect_error "row 11b: service.metricsPort=8080 is refused" "must not be 8080" --set service.metricsPort=8080

# 12. The Service cannot publish the same port twice.
expect_error "row 12: service.opsPort equal to service.port is refused" "They must differ." \
	--set service.opsPort=8081 --set service.port=8081

# 13. A port outside 1-65535 is not a port.
expect_error "row 13: service.opsPort=70000 is refused" "must be between 1 and 65535" --set service.opsPort=70000

# 14. A published ops port is an unauthenticated endpoint on the internet.
expect_error "row 14a: service.opsPort with a LoadBalancer Service is refused" \
	"would publish /metrics without authentication" --set service.opsPort=9090 --set service.type=LoadBalancer
expect_error "row 14b: service.opsPort with a NodePort Service is refused" \
	"would publish /metrics without authentication" --set service.opsPort=9090 --set service.type=NodePort
expect_error "row 14c: service.metricsPort with a LoadBalancer Service is refused" \
	"would publish /metrics without authentication" --set service.metricsPort=9090 --set service.type=LoadBalancer
expect_error "row 14d: service.opsPort with any other Service type is refused" \
	"would publish /metrics without authentication" --set service.opsPort=9090 --set service.type=ExternalName

# 15. The documented way out: no Service port, the pod is scraped directly.
if expect_render "row 15: a LoadBalancer Service without an ops port renders" \
	--set service.type=LoadBalancer --set 'env[0].name=BLOGFLOW_SERVER_OPS_PORT' --set 'env[0].value=9090'; then
	check_absent "$(count 'targetPort: metrics')" "row 15: the ops port is not in the Service"
fi

# 16. The injection must not disturb the webhook secret or the operator's own env.
if expect_render "row 16: opsPort with the webhook strategy and an unrelated env entry renders" \
	--set service.opsPort=9090 --set sync.strategy=webhook --set sync.webhook.secret=ci-placeholder \
	--set 'env[0].name=OTEL_SERVICE_NAME' --set 'env[0].value=blogflow'; then
	check_value "$(count 'name: BLOGFLOW_WEBHOOK_SECRET')" "1" "row 16: webhook secret once"
	check_value "$(count 'name: OTEL_SERVICE_NAME')" "1" "row 16: the operator's env entry once"
	check_value "$(count 'name: BLOGFLOW_SERVER_OPS_PORT')" "1" "row 16: the ops port once"
fi

# Persistence (issue #374): the chart creates no claim, so a volume needs yours.
# What the Deployment's volume $1 is made of, on one line. The eight spaces keep
# the entry of the same name under volumeMounts out.
volume() { printf '%s\n' "$OUT" | awk -v n="        - name: $1" '$0 == n {f = 1; next} /^        - / {f = 0} f' | sed 's/^ *//' | tr '\n' ' '; }
empty='emptyDir: {} '
claim() { echo "persistentVolumeClaim: claimName: \"$1\" "; }
on_c='--set persistence.content.enabled=true'
on_t='--set persistence.theme.enabled=true'
mine_c='--set persistence.content.existingClaim=my-content'
mine_t='--set persistence.theme.existingClaim=my-theme'
side='--set sync.strategy=sidecar --set sync.sidecar.repo=https://github.com/example/content.git'
hook='--set sync.strategy=webhook --set sync.webhook.secret=ci-placeholder'
refused() { # name, volume, release fullname, then helm args
	local name="$1" v="$2" full="$3"
	shift 3
	expect_error "$name is refused" "persistence.$v.enabled is true, but persistence.$v.existingClaim is empty." "$@"
	check_value "$(count "claim $full-$v for this chart")" "1" "$name: names $full-$v"
	check_value "$(count "set persistence.$v.enabled to false")" "1" "$name: offers enabled=false"
}
renders() { # name, content volume, theme volume, then helm args
	local name="$1" c="$2" t="$3"
	shift 3
	if expect_render "$name renders" "$@"; then
		check_value "$(volume content)|$(volume theme)" "$c|$t" "$name: volumes"
		check_absent "$(count 'kind: PersistentVolumeClaim')" "$name: no claim is created"
	fi
}

# The unquoted variables hold several helm arguments each.
# shellcheck disable=SC2086
{
	renders "row a: defaults" "$empty" "$empty"
	renders "row b: both claims" "$(claim my-content)" "$(claim my-theme)" $on_c $mine_c $on_t $mine_t
	renders "row c1: content claim only" "$(claim my-content)" "$empty" $on_c $mine_c
	renders "row c2: theme claim only" "$empty" "$(claim my-theme)" $on_t $mine_t
	refused "row d1: content without a claim, watch" content blogflow $on_c
	refused "row d2: content without a claim, webhook" content blogflow $on_c $hook
	refused "row e: theme without a claim" theme blogflow $on_t
	refused "row f: content without a claim, fullnameOverride" content site $on_c --set fullnameOverride=site
	refused "row g: a blank claim name" content blogflow $on_c --set-string 'persistence.content.existingClaim=  '
	refused "row g2: a null claim name" content blogflow $on_c --set persistence.content.existingClaim=null
	renders "row g3: claim names of digits" "$(claim 123)" "$(claim 456)" $on_c --set persistence.content.existingClaim=123 \
		$on_t --set persistence.theme.existingClaim=456
	renders "row g4: a padded claim name" "$(claim padded)" "$empty" $on_c --set-string 'persistence.content.existingClaim= padded '
	renders "row h: claim names while disabled" "$empty" "$empty" $mine_c $mine_t
	renders "row i1: sidecar, content without a claim" "$empty" "$empty" $side $on_c
	renders "row i2: sidecar, content with a claim" "$empty" "$empty" $side $on_c $mine_c
	refused "row j: sidecar, theme without a claim" theme blogflow $side $on_t
	renders "row j2: sidecar, theme claim" "$empty" "$(claim other-theme)" $side $on_t \
		--set-string 'persistence.theme.existingClaim= other-theme '
	renders "row j3: webhook, both claims" "$(claim my-content)" "$(claim my-theme)" $hook $on_c $mine_c $on_t $mine_t
	refused "row j4: webhook, theme without a claim" theme blogflow $hook $on_t
	renders "row k: sidecar, persistence.content=null" "$empty" "$empty" $side --set persistence.content=null
	renders "row l: leftover size and storageClass" "$(claim my-content)" "$empty" $on_c $mine_c \
		--set persistence.content.size=1Gi --set persistence.content.storageClass=fast
}

# Memory (issues #403, #482): the limit, GOMEMLIMIT at 90 % of it, and the startup window.
# Of container $1 in the manifest on stdin: memory limit | GOMEMLIMIT entries | startup window in seconds.
memory() {
	awk -v start="        - name: $1" '
		$0 == start { on = 1; next }
		/^        - / || /^      [^ ]/ { on = 0 }
		!on { next }
		/^          [a-zA-Z]/ { key = $1; part = "" }
		/^            [a-zA-Z]/ { part = $1 }
		key == "resources:" && part == "limits:" && $1 == "memory:" { limit = $2 }
		key == "startupProbe:" && $1 == "failureThreshold:" { n = $2 }
		key == "startupProbe:" && $1 == "periodSeconds:" { s = $2 }
		take { env = env $1 $2; take = 0 }
		/- name: GOMEMLIMIT$/ { take = 1 }
		END { print limit "|" env "|" n * s }'
}
memory_row() { # name, container, want, then helm args
	local name="$1" c="$2" want="$3"
	shift 3
	RC=0
	render "$@"
	check_value "$RC $(memory "$c" <<<"$OUT")" "0 $want" "$name"
}
std='512Mi|value:"483183820"|240'
# shellcheck disable=SC2086
{
	memory_row "row m1: defaults" blogflow "$std"
	memory_row "row m2: webhook" blogflow "$std" $hook
	memory_row "row m3: sidecar, BlogFlow" blogflow "$std" $side
	memory_row "row m4: sidecar, git-sync gets no variable" git-sync '64Mi||0' $side
}
memory_row "row m5: own value wins" blogflow '512Mi|value:"off"|240' \
	--set 'env[0].name=GOMEMLIMIT' --set-string 'env[0].value=off'
memory_row "row m6: own valueFrom wins" blogflow '512Mi|valueFrom:|240' --set 'env[0].name=GOMEMLIMIT' \
	--set 'env[0].valueFrom.configMapKeyRef.name=c' --set 'env[0].valueFrom.configMapKeyRef.key=k'
memory_row "row m5a: another variable keeps GOMEMLIMIT" blogflow "$std" --set 'env[0].name=A' --set-string 'env[0].value=1'
memory_row "row m5b: own value, listed second" blogflow '512Mi|value:"off"|240' \
	--set 'env[0].name=A' --set-string 'env[0].value=1' --set 'env[1].name=GOMEMLIMIT' --set-string 'env[1].value=off'
memory_row "row m5c: own value, listed first" blogflow '512Mi|value:"off"|240' \
	--set 'env[0].name=GOMEMLIMIT' --set-string 'env[0].value=off' --set 'env[1].name=A' --set-string 'env[1].value=1'
# limit=GOMEMLIMIT. An empty right side means that the chart sets no variable.
for row in 2=1 524288Ki=483183820 0.5Gi=483183820 1Ti=989560464998 1Pi=1013309916158361 1Ei=1037629354146162304 \
	500000k=450000000 500M=450000000 .5G=450000000 1T=900000000000 1P=900000000000000 1E=900000000000000000 \
	536870912000m=483183820 536870912000000u=483183820 536870912000000000n=483183820 \
	5e8=450000000 5E+8=450000000 +512Mi=483183820 ' 512Mi =483183820' 0= 0Mi= 0e5=; do
	want="${row#*=}"
	[ -z "$want" ] || want="value:\"$want\""
	RC=0
	render --set-string "resources.limits.memory=${row%%=*}"
	check_value "$RC $(memory blogflow <<<"$OUT" | cut -d'|' -f2)" "0 $want" "row m7: limit '${row%%=*}'"
done
memory_row "row m8: a limit written as a number" blogflow '536870912|value:"483183820"|240' \
	--set-json 'resources.limits.memory=536870912'
for key in resources resources.limits resources.limits.memory; do
	memory_row "row m9: $key=null sets no variable" blogflow '||240' --set "$key=null"
done
# Not a quantity, less than one byte, or too large for Go's int64.
for q in 512MB '512 Mi' 512mi 1K 1e 1e3Mi -1 512m 1e-400 11E 1e400; do
	expect_error "row m10: limit '$q' is refused" "resources.limits.memory is \"$q\", which the chart cannot use." \
		--set-string "resources.limits.memory=$q"
done
for f in webhook sidecar; do
	check_value "$(memory blogflow <"examples/k8s/$f/deployment.yaml")" '512Mi|value:"460MiB"|240' "row m11: $f example"
done
check_value "$(grep -c -x -e '          memory: 512M' -e '      - GOMEMLIMIT=460MiB' docker-compose.yml)" "2" "row m12: compose"

# deploy/azure (issues #431, #475, #490). CI compiles no Bicep, so these rows read the text.
azure=deploy/azure/modules/container-app.bicep
app=$(sed -n "/name: 'blogflow'\$/,/name: 'otel-collector'\$/p" "$azure")
check_value "$(grep -c -E "memory: '0.5Gi'|name: 'GOMEMLIMIT'|value: '460MiB'" <<<"$app")" "3" "row z1: Azure memory limit and GOMEMLIMIT"
check_value "$(awk '/type: .Startup./ { on = 1 } on && $1 == "periodSeconds:" { s = $2 } on && $1 == "failureThreshold:" { print s * $2; exit }' <<<"$app")" "240" "row z2: Azure startup window"
check_value "$(grep -A5 'traffic: \[' "$azure" | xargs)" "traffic: [ { latestRevision: true weight: 100 } ]" "row z3: Azure traffic rule"
check_value "$(grep -c -F -e '], empty(siteBaseUrl) ? [] : [' -e "name: 'BLOGFLOW_SITE_BASE_URL'" <<<"$app")" "2" "row z4: Azure leaves an empty address out"
check_value "$(grep -c -F 'siteBaseUrl: validatedSiteBaseUrl' deploy/azure/main.bicep)" "1" "row z5: Azure passes the address to the module"
# shellcheck disable=SC2016
check_value "$(grep -c -F -e 'SITE_BASE_URL: ${{ vars.SITE_BASE_URL }}' -e 'siteBaseUrl="$SITE_BASE_URL"' .github/workflows/deploy.yml)" "2" "row z6: Deploy passes the address"

echo "--------------------------------------------------------------------------"
# Every assertion must run. A row that skips a check because an earlier test failed
# would otherwise leave PASS short and still report success.
RAN=$((PASS + FAIL))
if [ "$RAN" -ne "$EXPECTED_CHECKS" ]; then
	FAIL=$((FAIL + 1))
	echo "  FAIL  ran $RAN assertions, expected $EXPECTED_CHECKS: a check was skipped"
fi
echo "rows: $PASS passed, $FAIL failed"
if [ "$FAIL" -gt 0 ]; then
	exit 1
fi
