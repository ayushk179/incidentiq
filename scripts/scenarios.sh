#!/usr/bin/env bash
# Run one of five failure scenarios against the demo microservices.
# Usage: ./scripts/scenarios.sh [a|b|c|d|e]
#
# Services are assumed to be running and port-mapped to localhost:
#   order-service    -> localhost:8081
#   payment-service  -> localhost:8082
#   inventory-service -> localhost:8083

set -euo pipefail

ORDER_URL="${ORDER_URL:-http://localhost:8081}"
PAYMENT_URL="${PAYMENT_URL:-http://localhost:8082}"
INVENTORY_URL="${INVENTORY_URL:-http://localhost:8083}"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

info()  { echo -e "${GREEN}[INFO]${NC} $*"; }
warn()  { echo -e "${YELLOW}[WARN]${NC} $*"; }
error() { echo -e "${RED}[ERR]${NC}  $*"; }

reset_all() {
  curl -sf -X POST "$PAYMENT_URL/control?mode=reset"   > /dev/null
  curl -sf -X POST "$INVENTORY_URL/control?mode=reset" > /dev/null
  curl -sf -X POST "$ORDER_URL/control?mode=reset"     > /dev/null
}

place_order() {
  # Request IDs must be unique per run, as in real traffic: a fixed ID would
  # merge separate runs of a scenario into one request timeline.
  local id="$1" amount="$2" item="$3"
  info "Placing order: id=$id amount=$amount item=$item"
  curl -s -X POST "$ORDER_URL/order" \
    -H "Content-Type: application/json" \
    -H "X-Request-ID: req-scenario-$id-$(date +%H%M%S)" \
    -d "{\"orderId\":\"$id\",\"amount\":$amount,\"item\":\"$item\"}" \
    | cat   # print raw response; jq not required
  echo
}

scenario_a() {
  info "=== Scenario A: payment-service timeout ==="
  warn "payment-service will sleep 10s; order-service HTTP client times out at 5s"
  curl -sf -X POST "$PAYMENT_URL/control?mode=timeout" > /dev/null
  place_order "ord-A001" 99.99 "widget"
  reset_all
  info "Scenario A done. Check logs: order-service logs 'payment failed' with a deadline error."
}

scenario_b() {
  info "=== Scenario B: inventory-service 500 ==="
  curl -sf -X POST "$INVENTORY_URL/control?mode=error" > /dev/null
  place_order "ord-B001" 49.99 "gadget"
  reset_all
  info "Scenario B done. inventory-service logs 'simulated out-of-stock'; order-service logs 'inventory reservation failed'."
}

scenario_c() {
  info "=== Scenario C: payment-service returns invalid JSON ==="
  curl -sf -X POST "$PAYMENT_URL/control?mode=badresponse" > /dev/null
  place_order "ord-C001" 199.00 "device"
  reset_all
  info "Scenario C done. order-service logs 'payment-service bad response body'."
}

scenario_d() {
  info "=== Scenario D: cascading failure — both payment AND inventory fail ==="
  curl -sf -X POST "$PAYMENT_URL/control?mode=error"    > /dev/null
  curl -sf -X POST "$INVENTORY_URL/control?mode=error"  > /dev/null
  place_order "ord-D001" 149.50 "phone"
  reset_all
  info "Scenario D done. Order fails at payment; inventory error never reached (payment fails first)."
}

scenario_e() {
  info "=== Scenario E: order-service panic ==="
  warn "order-service will panic; recovery middleware catches it and returns 500"
  curl -sf -X POST "$ORDER_URL/control?mode=panic" > /dev/null
  place_order "ord-E001" 74.99 "tablet"
  reset_all
  info "Scenario E done. order-service logs 'panic recovered'."
}

case "${1:-}" in
  a) scenario_a ;;
  b) scenario_b ;;
  c) scenario_c ;;
  d) scenario_d ;;
  e) scenario_e ;;
  *)
    echo "Usage: $0 [a|b|c|d|e]"
    echo ""
    echo "  a  payment-service timeout"
    echo "  b  inventory-service 500 error"
    echo "  c  payment-service bad JSON response"
    echo "  d  cascading failure (payment + inventory both fail)"
    echo "  e  order-service panic"
    exit 1
    ;;
esac
