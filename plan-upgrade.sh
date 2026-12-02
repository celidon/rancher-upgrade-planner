#!/usr/bin/env bash
set -euo pipefail

CURRENT_RANCHER=""
TARGET_RANCHER="latest"
CURRENT_K8S=""
TARGET_K8S=""
DOWNSTREAM_K8S=""
TARGET_DOWNSTREAM_K8S=""
NODE_OS=""
WINDOW_RAW="48h"
MAINT_START=""
WEEKENDS_ONLY=false
GET_COMP_BIN="../get-comp/get-comp"
JSON_OUT=false

HARVESTER_MATRIX_URL="https://www.suse.com/suse-harvester/support-matrix/all-supported-versions/"

TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT

usage() {
  cat <<EOF
Usage: $0 -c <current_rancher> -k <current_k8s> [options]

Required:
  -c, --current-rancher VERSION       Current Rancher version (e.g., 2.11.5)
  -k, --current-k8s VERSION           Current local/Rancher Kubernetes minor version (e.g., v1.31)

Options:
  -t, --target-rancher VERSION        Target Rancher version (default: latest)
      --target-k8s VERSION            Target local/Rancher Kubernetes minor version (default: min required by target Rancher)
  -d, --downstream-k8s VERSION        Current downstream cluster Kubernetes minor version (default: same as -k)
      --target-downstream-k8s VERSION Target downstream cluster Kubernetes minor version (default: same as --target-k8s)
      --os "OS VERSION"               Current node OS & version (e.g., "SLES 15 SP5" or "RHEL 8.10")
  -w, --window DURATION               Testing window between steps: 24h to 168h / 1w (default: 48h)
  -s, --start "YYYY-MM-DD HH:MM"      Optional expected start of maintenance window (defaults to relative +0h, +48h, ...)
      --weekends                      Schedule upgrade steps only on weekends (Sat/Sun)
      --bin PATH                      Path to compiled get-comp binary (default: ../get-comp/get-comp)
      --json                          Output plan as JSON instead of formatted text
  -h, --help                          Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    -c|--current-rancher)         CURRENT_RANCHER="$2"; shift 2 ;;
    -t|--target-rancher)          TARGET_RANCHER="$2"; shift 2 ;;
    -k|--current-k8s)             CURRENT_K8S="$2"; shift 2 ;;
    --target-k8s)                 TARGET_K8S="$2"; shift 2 ;;
    -d|--downstream-k8s)          DOWNSTREAM_K8S="$2"; shift 2 ;;
    --target-downstream-k8s)      TARGET_DOWNSTREAM_K8S="$2"; shift 2 ;;
    --os)                         NODE_OS="$2"; shift 2 ;;
    -w|--window)                  WINDOW_RAW="$2"; shift 2 ;;
    -s|--start)                   MAINT_START="$2"; shift 2 ;;
    --weekends)                   WEEKENDS_ONLY=true; shift ;;
    --bin)                        GET_COMP_BIN="$2"; shift 2 ;;
    --json)                       JSON_OUT=true; shift ;;
    -h|--help)                    usage; exit 0 ;;
    *)                            echo "Unknown option: $1" >&2; usage; exit 1 ;;
  esac
done

if [[ -z "$CURRENT_RANCHER" || -z "$CURRENT_K8S" ]]; then
  echo "Error: -c/--current-rancher and -k/--current-k8s are required." >&2
  usage
  exit 1
fi

[[ -z "$DOWNSTREAM_K8S" ]] && DOWNSTREAM_K8S="$CURRENT_K8S"
[[ -z "$TARGET_DOWNSTREAM_K8S" && -n "$TARGET_K8S" ]] && TARGET_DOWNSTREAM_K8S="$TARGET_K8S"

command -v jq >/dev/null 2>&1 || { echo "Error: 'jq' is required." >&2; exit 1; }
if [[ ! -x "$GET_COMP_BIN" ]] && ! command -v "$GET_COMP_BIN" >/dev/null 2>&1; then
  echo "Error: Could not find executable '$GET_COMP_BIN'." >&2
  exit 1
fi

parse_window_hours() {
  local raw="${1,,}"
  if [[ "$raw" =~ ^([0-9]+)([hdw]?)$ ]]; then
    local val="${BASH_REMATCH[1]}"
    local unit="${BASH_REMATCH[2]:-h}"
    local hours=0
    case "$unit" in
      h) hours="$val" ;;
      d) hours=$((val * 24)) ;;
      w) hours=$((val * 168)) ;;
    esac
    if (( hours < 24 || hours > 168 )); then
      echo "Error: Testing window must be between 24h and 168h (1w); got ${hours}h." >&2
      exit 1
    fi
    echo "$hours"
  else
    echo "Error: Invalid testing window '$raw'. Use e.g. 24h, 48h, 3d, or 1w." >&2
    exit 1
  fi
}

WINDOW_HOURS=$(parse_window_hours "$WINDOW_RAW")

USE_CONCRETE_DATES=false
CURRENT_STEP_EPOCH=0
MAINT_TIME_OF_DAY="00:00"

snap_to_weekend() {
  local ep="$1"
  local dow
  dow=$(date -d "@$ep" +%u)
  if (( dow == 6 || dow == 7 )); then
    echo "$ep"
    return
  fi
  local days_to_sat=$(( 6 - dow ))
  date -d "$(date -d "@$(( ep + days_to_sat * 86400 ))" "+%Y-%m-%d") ${MAINT_TIME_OF_DAY}" +%s
}

if [[ -n "$MAINT_START" ]]; then
  if ! CURRENT_STEP_EPOCH=$(date -d "$MAINT_START" +%s 2>/dev/null); then
    echo "Error: Invalid maintenance start date/time '$MAINT_START'. Use e.g. '2026-12-05 22:00'." >&2
    exit 1
  fi
  USE_CONCRETE_DATES=true
  MAINT_TIME_OF_DAY=$(date -d "@$CURRENT_STEP_EPOCH" "+%H:%M")
  [[ "$WEEKENDS_ONLY" == true ]] && CURRENT_STEP_EPOCH=$(snap_to_weekend "$CURRENT_STEP_EPOCH")
elif [[ "$WEEKENDS_ONLY" == true ]]; then
  USE_CONCRETE_DATES=true
  CURRENT_STEP_EPOCH=$(snap_to_weekend "$(date +%s)")
fi

strip_v() { echo "${1#v}"; }
get_major() { local v="${1#v}"; echo "${v%%.*}"; }
get_minor() { local v="${1#v}"; local r="${v#*.}"; echo "${r%%.*}"; }
get_patch() {
  local v="${1#v}"
  if [[ "$v" =~ ^[0-9]+\.[0-9]+\.([0-9]+) ]]; then
    echo "${BASH_REMATCH[1]}"
  else
    echo "0"
  fi
}

# Normalize backup operator string to its minor/major release line (e.g., "108.0.2+up8.0.2" -> "v8.0.x")
normalize_backup_op() {
  local raw="$1"
  if [[ "$raw" =~ v?([0-9]+)\.([0-9]+) ]]; then
    echo "v${BASH_REMATCH[1]}.${BASH_REMATCH[2]}.x"
  else
    echo "$raw"
  fi
}

# 1. Discover published latest patches per minor branch via get-comp
VERSIONS_FILE="$TMP_DIR/versions.json"
if ! "$GET_COMP_BIN" versions rancher > "$VERSIONS_FILE"; then
  echo "Error: Failed to discover Rancher versions via '$GET_COMP_BIN versions rancher'." >&2
  exit 1
fi

declare -A LATEST_PATCHES
DISCOVERED_LATEST=""
while IFS=$'\t' read -r k v; do
  if [[ "$k" == "__LATEST__" ]]; then
    DISCOVERED_LATEST="$v"
  else
    LATEST_PATCHES["$k"]="$v"
  fi
done < <(jq -r '
  "__LATEST__\t\(.latest // "")",
  (.latest_patches // {} | to_entries[] | "\(.key)\t\(.value)")
' "$VERSIONS_FILE")

[[ "${TARGET_RANCHER,,}" == "latest" ]] && TARGET_RANCHER="$DISCOVERED_LATEST"

CUR_R_STR=$(strip_v "$CURRENT_RANCHER")
TGT_R_STR=$(strip_v "$TARGET_RANCHER")

CUR_R_MAJ=$(get_major "$CUR_R_STR")
CUR_R_MIN=$(get_minor "$CUR_R_STR")
CUR_R_PAT=$(get_patch "$CUR_R_STR")

TGT_R_MAJ=$(get_major "$TGT_R_STR")
TGT_R_MIN=$(get_minor "$TGT_R_STR")
TGT_R_PAT=$(get_patch "$TGT_R_STR")

if (( TGT_R_MAJ < CUR_R_MAJ || (TGT_R_MAJ == CUR_R_MAJ && TGT_R_MIN < CUR_R_MIN) || (TGT_R_MAJ == CUR_R_MAJ && TGT_R_MIN == CUR_R_MIN && TGT_R_PAT < CUR_R_PAT) )); then
  echo "Error: Target Rancher ($TGT_R_STR) is older than current ($CUR_R_STR)." >&2
  exit 1
fi

# 2. Build latest-to-latest sequential minor hops
HOPS=("$CUR_R_STR")

CUR_LATEST_PATCH="${LATEST_PATCHES["${CUR_R_MAJ}.${CUR_R_MIN}"]:-}"
if [[ -n "$CUR_LATEST_PATCH" && "$CUR_LATEST_PATCH" != "$CUR_R_STR" ]]; then
  CUR_LATEST_PAT_NUM=$(get_patch "$CUR_LATEST_PATCH")
  (( CUR_LATEST_PAT_NUM > CUR_R_PAT )) && HOPS+=("$CUR_LATEST_PATCH")
fi

if (( CUR_R_MAJ == TGT_R_MAJ && CUR_R_MIN == TGT_R_MIN )); then
  [[ "$TGT_R_STR" != "${HOPS[-1]}" ]] && HOPS+=("$TGT_R_STR")
else
  for (( m = CUR_R_MIN + 1; m < TGT_R_MIN; m++ )); do
    MID_PATCH="${LATEST_PATCHES["${CUR_R_MAJ}.${m}"]:-}"
    if [[ -n "$MID_PATCH" ]]; then
      HOPS+=("$MID_PATCH")
    else
      echo "Warning: Could not auto-discover latest patch for ${CUR_R_MAJ}.${m}; falling back to ${CUR_R_MAJ}.${m}.0" >&2
      HOPS+=("${CUR_R_MAJ}.${m}.0")
    fi
  done
  [[ "$TGT_R_STR" != "${HOPS[-1]}" ]] && HOPS+=("$TGT_R_STR")
fi

# 3. Fetch all hops in a single get-comp call
RAW_FILE="$TMP_DIR/raw_hops.json"
HOPS_FILE="$TMP_DIR/hops.json"

"$GET_COMP_BIN" rancher "${HOPS[@]}" -k -o -l -a > "$RAW_FILE" || true

if ! jq -c 'if type == "array" then . else [.] end' "$RAW_FILE" > "$HOPS_FILE"; then
  echo "Error: Invalid JSON returned by '$GET_COMP_BIN rancher ${HOPS[*]} -k -o -l -a'." >&2
  exit 1
fi

HOP_ERRORS=$(jq -r '.[] | select(.error != null) | "  - \(.requested_version // .version // "unknown"): \(.error) (\(.source_url))"' "$HOPS_FILE")
if [[ -n "$HOP_ERRORS" ]]; then
  echo "Error: One or more Rancher versions could not be fetched from the support matrix:" >&2
  echo "$HOP_ERRORS" >&2
  echo "Published versions found on SUSE's index:" >&2
  for k in "${!LATEST_PATCHES[@]}"; do
    echo "  - $k: ${LATEST_PATCHES[$k]}" >&2
  done
  exit 1
fi

# 4. Pre-extract all hop fields into Bash indexed arrays in one jq invocation
declare -a HOP_VER HOP_LOW_K8S HOP_HIGH_K8S HOP_BKP HOP_LH HOP_URL
while IFS=$'\t' read -r ver low high bkp lh url; do
  HOP_VER+=("$ver")
  HOP_LOW_K8S+=("$low")
  HOP_HIGH_K8S+=("$high")
  HOP_BKP+=("$(normalize_backup_op "$bkp")")
  HOP_LH+=("$lh")
  HOP_URL+=("$url")
done < <(jq -r '
  .[] |
  (
    [
      (.apps // empty)
      | if type == "array" then .[]
        elif type == "object" then .[] | if type == "array" then .[] else empty end
        else empty end
      | select((tostring | ascii_downcase) | contains("backup"))
      | [ .[] | select(type == "string" and test("v?[0-9]+\\.[0-9]+")) ]
      | .[0] // empty
    ] | .[0] // "matching Rancher minor release"
  ) as $bkp |
  (
    [
      (.longhorn // [])
      | if type == "array" then .[] else empty end
      | to_entries[]
      | select((.value | tostring) | test("v?[0-9]+\\.[0-9]+"))
      | select((.key | ascii_downcase) | test("rancher") | not)
      | .value
    ] | unique | if length > 0 then join(", ") else "Refer to the official SUSE Rancher Support Matrix" end
  ) as $lh |
  "\(.version)\t\(.kubernetes.lowest // "")\t\(.kubernetes.highest // "")\t\($bkp)\t\($lh)\t\(.source_url)"
' "$HOPS_FILE")

evaluate_os() {
  local os_input="$1"
  if [[ -z "$os_input" ]]; then
    echo "Not provided (pass --os 'SLES 15 SP6' to check OS compatibility)"
    return
  fi

  local lower_input="${os_input,,}"
  # Split input into leading OS name (before first digit) and version part
  local os_name_query="" ver_part=""
  if [[ "$lower_input" =~ ^([^0-9]+)[[:space:]]*([0-9].*)$ ]]; then
    os_name_query=$(echo "${BASH_REMATCH[1]}" | xargs)
    ver_part=$(echo "${BASH_REMATCH[2]}" | xargs)
  else
    os_name_query=$(echo "$lower_input" | xargs)
  fi

  local matched_family=""
  while IFS= read -r family; do
    local lf="${family,,}"
    if [[ ( -n "$os_name_query" && "$lf" == *"$os_name_query"* ) || "$lower_input" == *"$lf"* ]]; then
      matched_family="$family"
      break
    fi
  done < <(jq -r '.[-1].os // {} | keys[]' "$HOPS_FILE")

  if [[ -z "$matched_family" ]]; then
    local avail
    avail=$(jq -r '.[-1].os // {} | to_entries | map("\(.key) (\(.value | join("/")))") | join(", ")' "$HOPS_FILE")
    echo "[UPGRADE_NEEDED] OS '$os_input' is not in the target matrix. Supported: $avail"
    return
  fi

  local supported_list
  supported_list=$(jq -r --arg f "$matched_family" '.[-1].os[$f] | join(", ")' "$HOPS_FILE")

  if [[ -z "$ver_part" ]]; then
    echo "[CHECK_MINOR] Family '$matched_family' is supported on versions: $supported_list"
    return
  fi

  local norm_ver="${ver_part//-/ }"
  while IFS= read -r sv; do
    local norm_sv="${sv,,}"
    norm_sv="${norm_sv//-/ }"
    if [[ "$norm_sv" == "$norm_ver" || "$norm_sv" == *"$norm_ver"* || "$norm_ver" == *"$norm_sv"* ]]; then
      echo "[OK] '$os_input' is supported (matches $matched_family: $sv)"
      return
    fi
  done < <(jq -r --arg f "$matched_family" '.[-1].os[$f][]' "$HOPS_FILE")

  echo "[UPGRADE_NEEDED] OS UPGRADE REQUIRED: '$os_input' is NOT supported on target Rancher. Supported $matched_family versions: $supported_list"
}

CUR_K_MAJ=$(get_major "$CURRENT_K8S")
CUR_K_MIN=$(get_minor "$CURRENT_K8S")
START_K8S_FMT="v${CUR_K_MAJ}.${CUR_K_MIN}"

CUR_DS_MAJ=$(get_major "$DOWNSTREAM_K8S")
CUR_DS_MIN=$(get_minor "$DOWNSTREAM_K8S")
START_DS_K8S_FMT="v${CUR_DS_MAJ}.${CUR_DS_MIN}"

ELAPSED_HOURS=0
FIRST_WINDOW_STR="+0h"
LAST_WINDOW_STR="+0h"
if [[ "$USE_CONCRETE_DATES" == true ]]; then
  FIRST_WINDOW_STR=$(date -d "@$CURRENT_STEP_EPOCH" "+%a %Y-%m-%d %H:%M")
  LAST_WINDOW_STR="$FIRST_WINDOW_STR"
fi

STEP_NUM=1
declare -a STEP_JSON_LINES=()

json_escape() {
  local s="$1"
  s=${s//\\/\\\\}
  s=${s//\"/\\\"}
  s=${s//$'\n'/\\n}
  s=${s//$'\r'/\\r}
  s=${s//$'\t'/\\t}
  printf '"%s"' "$s"
}

add_step() {
  local action="$1"
  local window_note="$2"
  shift 2

  local schedule_label
  if [[ "$USE_CONCRETE_DATES" == true ]]; then
    schedule_label=$(date -d "@$CURRENT_STEP_EPOCH" "+%a %Y-%m-%d %H:%M")
  else
    schedule_label="+${ELAPSED_HOURS}h"
  fi
  LAST_WINDOW_STR="$schedule_label"

  local checks_arr="["
  local first=true
  for chk in "$@"; do
    [[ "$first" == true ]] && first=false || checks_arr+=","
    checks_arr+=$(json_escape "$chk")
  done
  checks_arr+="]"

  STEP_JSON_LINES+=("{\"step\":${STEP_NUM},\"schedule\":$(json_escape "$schedule_label"),\"action\":$(json_escape "$action"),\"pre_checks_and_backups\":${checks_arr},\"testing_window\":$(json_escape "$window_note")}")

  STEP_NUM=$((STEP_NUM + 1))
  ELAPSED_HOURS=$((ELAPSED_HOURS + WINDOW_HOURS))

  if [[ "$USE_CONCRETE_DATES" == true ]]; then
    CURRENT_STEP_EPOCH=$(( CURRENT_STEP_EPOCH + WINDOW_HOURS * 3600 ))
    [[ "$WEEKENDS_ONLY" == true ]] && CURRENT_STEP_EPOCH=$(snap_to_weekend "$CURRENT_STEP_EPOCH")
  fi
}

HOP_COUNT=${#HOP_VER[@]}
LAST_IDX=$((HOP_COUNT - 1))
START_BACKUP_OP="${HOP_BKP[0]}"
TARGET_BACKUP_OP="${HOP_BKP[$LAST_IDX]}"
TARGET_LONGHORN="${HOP_LH[$LAST_IDX]}"
TARGET_MATRIX_URL="${HOP_URL[$LAST_IDX]}"
OS_STATUS=$(evaluate_os "$NODE_OS")

# Walk through Rancher hops and interleave required Local & Downstream Kubernetes minor upgrades
for (( i = 1; i < HOP_COUNT; i++ )); do
  PREV_IDX=$((i - 1))
  PREV_VER="${HOP_VER[$PREV_IDX]}"
  NEXT_VER="${HOP_VER[$i]}"
  NEXT_URL="${HOP_URL[$i]}"
  LOW_K_MIN=$(get_minor "${HOP_LOW_K8S[$i]}")

  PREV_BKP="${HOP_BKP[$PREV_IDX]}"
  NEXT_BKP="${HOP_BKP[$i]}"
  NEXT_LH="${HOP_LH[$i]}"

  while (( CUR_K_MIN < LOW_K_MIN )); do
    NEXT_K_MIN=$((CUR_K_MIN + 1))
    add_step \
      "Upgrade Local/Rancher Kubernetes v${CUR_K_MAJ}.${CUR_K_MIN} -> v${CUR_K_MAJ}.${NEXT_K_MIN} (on Rancher ${PREV_VER})" \
      "${WINDOW_HOURS} hours soak/validation before next maintenance window" \
      "Take etcd snapshot AND Rancher backup (Use Rancher Backup Operator ${PREV_BKP})."
    CUR_K_MIN=$NEXT_K_MIN
  done

  while (( CUR_DS_MIN < LOW_K_MIN )); do
    NEXT_DS_MIN=$((CUR_DS_MIN + 1))
    add_step \
      "Upgrade Downstream Cluster Kubernetes v${CUR_DS_MAJ}.${CUR_DS_MIN} -> v${CUR_DS_MAJ}.${NEXT_DS_MIN} (managed by Rancher ${PREV_VER})" \
      "${WINDOW_HOURS} hours soak/validation before next maintenance window" \
      "Take downstream cluster etcd snapshots and workload/persistent volume backups before draining nodes." \
      "Verify CNI, Ingress, and workload API deprecations for v${CUR_DS_MAJ}.${NEXT_DS_MIN} in the official SUSE Rancher Support Matrix (${NEXT_URL})."
    CUR_DS_MIN=$NEXT_DS_MIN
  done

  BKP_ACTION="Use Rancher Backup Operator ${PREV_BKP} for pre-upgrade backup."
  if [[ "$PREV_BKP" != "$NEXT_BKP" ]]; then
    BKP_ACTION="Use Rancher Backup Operator ${PREV_BKP} before upgrading; after Rancher reaches ${NEXT_VER}, use Rancher Backup Operator ${NEXT_BKP}."
  fi

  add_step \
    "Upgrade Rancher ${PREV_VER} -> ${NEXT_VER} (Local K8s: v${CUR_K_MAJ}.${CUR_K_MIN}, Downstream K8s: v${CUR_DS_MAJ}.${CUR_DS_MIN})" \
    "${WINDOW_HOURS} hours soak/validation before next maintenance window" \
    "$BKP_ACTION" \
    "Wait for downstream cattle-cluster-agent and fleet-agent pods to finish updating and return to Active state." \
    "Verify Longhorn compatibility (Rancher ${NEXT_VER} supports Longhorn ${NEXT_LH}) in the official SUSE Rancher Support Matrix (${NEXT_URL})." \
    "If running on Harvester, verify Harvester compatibility with Rancher ${NEXT_VER} in the official SUSE Harvester Support Matrix (${HARVESTER_MATRIX_URL})."
done

FINAL_VER="${HOP_VER[$LAST_IDX]}"
FINAL_LOW="${HOP_LOW_K8S[$LAST_IDX]}"
FINAL_HIGH="${HOP_HIGH_K8S[$LAST_IDX]}"
FINAL_LOW_MIN=$(get_minor "$FINAL_LOW")
FINAL_HIGH_MIN=$(get_minor "$FINAL_HIGH")

DESIRED_K_MIN=$FINAL_LOW_MIN
if [[ -n "$TARGET_K8S" ]]; then
  DESIRED_K_MIN=$(get_minor "$TARGET_K8S")
  if (( DESIRED_K_MIN > FINAL_HIGH_MIN )); then
    echo "Error: Target Kubernetes $TARGET_K8S exceeds max supported $FINAL_HIGH for Rancher $FINAL_VER." >&2
    exit 1
  fi
  (( DESIRED_K_MIN < FINAL_LOW_MIN )) && DESIRED_K_MIN=$FINAL_LOW_MIN
fi

while (( CUR_K_MIN < DESIRED_K_MIN )); do
  NEXT_K_MIN=$((CUR_K_MIN + 1))
  add_step \
    "Upgrade Local/Rancher Kubernetes v${CUR_K_MAJ}.${CUR_K_MIN} -> v${CUR_K_MAJ}.${NEXT_K_MIN} (on Rancher ${FINAL_VER})" \
    "${WINDOW_HOURS} hours soak/validation before next maintenance window" \
    "Take etcd snapshot AND Rancher backup (Use Rancher Backup Operator ${TARGET_BACKUP_OP})."
  CUR_K_MIN=$NEXT_K_MIN
done

DESIRED_DS_MIN=$FINAL_LOW_MIN
if [[ -n "$TARGET_DOWNSTREAM_K8S" ]]; then
  DESIRED_DS_MIN=$(get_minor "$TARGET_DOWNSTREAM_K8S")
  if (( DESIRED_DS_MIN > FINAL_HIGH_MIN )); then
    echo "Error: Target downstream Kubernetes $TARGET_DOWNSTREAM_K8S exceeds max supported $FINAL_HIGH for Rancher $FINAL_VER." >&2
    exit 1
  fi
  (( DESIRED_DS_MIN < FINAL_LOW_MIN )) && DESIRED_DS_MIN=$FINAL_LOW_MIN
fi

while (( CUR_DS_MIN < DESIRED_DS_MIN )); do
  NEXT_DS_MIN=$((CUR_DS_MIN + 1))
  add_step \
    "Upgrade Downstream Cluster Kubernetes v${CUR_DS_MAJ}.${CUR_DS_MIN} -> v${CUR_DS_MAJ}.${NEXT_DS_MIN} (managed by Rancher ${FINAL_VER})" \
    "${WINDOW_HOURS} hours soak/validation before sign-off" \
    "Take downstream cluster etcd snapshots and workload/persistent volume backups before upgrading nodes." \
    "Verify CNI, Ingress, and workload compatibility on v${CUR_DS_MAJ}.${NEXT_DS_MIN} in the official SUSE Rancher Support Matrix (${TARGET_MATRIX_URL})."
  CUR_DS_MIN=$NEXT_DS_MIN
done

END_K8S_FMT="v${CUR_K_MAJ}.${CUR_K_MIN}"
END_DS_K8S_FMT="v${CUR_DS_MAJ}.${CUR_DS_MIN}"
START_R_FMT="${HOP_VER[0]}"
HOP_PATH_STR=$(IFS=" -> "; echo "${HOP_VER[*]}")

STEPS_FILE="$TMP_DIR/steps.json"
if (( ${#STEP_JSON_LINES[@]} == 0 )); then
  echo '[]' > "$STEPS_FILE"
else
  printf '%s\n' "${STEP_JSON_LINES[@]}" | jq -s '.' > "$STEPS_FILE"
fi

if [[ "$JSON_OUT" == true ]]; then
  jq -n \
    --arg cur_r "$START_R_FMT" \
    --arg tgt_r "$FINAL_VER" \
    --arg path "$HOP_PATH_STR" \
    --arg start_k "$START_K8S_FMT" \
    --arg end_k "$END_K8S_FMT" \
    --arg start_ds_k "$START_DS_K8S_FMT" \
    --arg end_ds_k "$END_DS_K8S_FMT" \
    --arg range "${FINAL_LOW} - ${FINAL_HIGH}" \
    --arg first_win "$FIRST_WINDOW_STR" \
    --arg last_win "$LAST_WINDOW_STR" \
    --argjson wknd "$WEEKENDS_ONLY" \
    --argjson win "$WINDOW_HOURS" \
    --arg start_bkp "$START_BACKUP_OP" \
    --arg tgt_bkp "$TARGET_BACKUP_OP" \
    --arg lh "$TARGET_LONGHORN" \
    --arg os_chk "$OS_STATUS" \
    --arg r_url "$TARGET_MATRIX_URL" \
    --arg h_url "$HARVESTER_MATRIX_URL" \
    --slurpfile steps "$STEPS_FILE" \
    '{
      summary: {
        current_rancher: $cur_r,
        target_rancher: $tgt_r,
        rancher_hop_path: $path,
        starting_local_k8s: $start_k,
        ending_local_k8s: $end_k,
        starting_downstream_k8s: $start_ds_k,
        ending_downstream_k8s: $end_ds_k,
        target_rancher_k8s_range: $range,
        first_maintenance_window: $first_win,
        final_maintenance_window: $last_win,
        weekends_only: $wknd,
        testing_window_hours: $win,
        starting_backup_operator: $start_bkp,
        target_backup_operator: $tgt_bkp,
        target_longhorn_versions: $lh,
        os_check: $os_chk,
        rancher_support_matrix: $r_url,
        harvester_support_matrix: $h_url
      },
      steps: $steps[0]
    }'
  exit 0
fi

echo "========================================================================"
echo "UPGRADE PLAN: Rancher ${START_R_FMT} -> ${FINAL_VER}"
echo "Local K8s: ${START_K8S_FMT} -> ${END_K8S_FMT} | Downstream K8s: ${START_DS_K8S_FMT} -> ${END_DS_K8S_FMT}"
echo "========================================================================"
echo "Rancher Hop Path         : ${HOP_PATH_STR}"
echo "Target K8s Support Range : ${FINAL_LOW} - ${FINAL_HIGH}"
if [[ "$USE_CONCRETE_DATES" == true ]]; then
  echo "First Maintenance Window : ${FIRST_WINDOW_STR} (Weekends only: ${WEEKENDS_ONLY})"
  echo "Final Maintenance Window : ${LAST_WINDOW_STR}"
else
  echo "Schedule Mode            : Relative offsets (+0h, +${WINDOW_HOURS}h, ...)"
fi
echo "Testing Window / Step    : ${WINDOW_HOURS} hours"
echo "Backup Operator (Start)  : ${START_BACKUP_OP}"
echo "Backup Operator (Target) : ${TARGET_BACKUP_OP}"
echo "Longhorn Compatibility   : ${TARGET_LONGHORN}"
echo "Harvester Compatibility  : Refer to official SUSE Harvester Support Matrix"
echo "OS Compatibility         : ${OS_STATUS}"
echo "Rancher Support Matrix   : ${TARGET_MATRIX_URL}"
echo "Harvester Support Matrix : ${HARVESTER_MATRIX_URL}"
echo "------------------------------------------------------------------------"

if (( ${#STEP_JSON_LINES[@]} == 0 )); then
  echo -e "\nNo upgrades required — your current Rancher, local Kubernetes, and downstream Kubernetes versions are already at target."
  exit 0
fi

jq -r '.[] |
  "\nStep \(.step) [\(.schedule)]: \(.action)\n" +
  (.pre_checks_and_backups | map("  - " + .) | join("\n")) +
  "\n  - Testing Window: \(.testing_window)"' "$STEPS_FILE"
echo
