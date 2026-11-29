#!/usr/bin/env bash
set -uo pipefail

echo "=========================================="
echo " 1. HEALTH & READINESS CHECKS"
echo "=========================================="
echo "[GET /healthz]"
curl -s localhost:8081/healthz | jq .
echo "[GET /readyz]"
curl -s localhost:8081/readyz | jq .

echo ""
echo "=========================================="
echo " 2. CREATE WALLETS (EPISODE DEMO)"
echo "=========================================="
# Unique suffix per run to avoid unique constraint collisions
SUFFIX=$(date +%s%N | cut -b1-12)
ALICE_OWNER="a11ce000-0000-4000-8000-${SUFFIX}"
BOB_OWNER="b0b00000-0000-4000-8000-${SUFFIX}"

A=$(curl -s localhost:8081/v1/wallets -d "{\"owner_id\":\"$ALICE_OWNER\", \"currency\":\"USD\"}" | jq -r .id)
echo "Wallet A (Alice) ID: $A"

B=$(curl -s localhost:8081/v1/wallets -d "{\"owner_id\":\"$BOB_OWNER\", \"currency\":\"USD\"}" | jq -r .id)
echo "Wallet B (Bob)   ID: $B"

echo ""
echo "=========================================="
echo " 3. DEPOSIT \$25.00 (2500 cents) INTO ALICE"
echo "=========================================="
curl -s -i localhost:8081/v1/wallets/$A/deposits \
  -H "Idempotency-Key: dep-$A" \
  -d '{"amount":2500,"currency":"USD"}'

echo ""
echo "=========================================="
echo " 4. REPLAY DEPOSIT (IDEMPOTENT CACHE TEST)"
echo "=========================================="
curl -s -i localhost:8081/v1/wallets/$A/deposits \
  -H "Idempotency-Key: dep-$A" \
  -d '{"amount":2500,"currency":"USD"}'

echo ""
echo "=========================================="
echo " 5. TRANSFER \$10.00 (1000 cents) ALICE -> BOB"
echo "=========================================="
curl -s -i localhost:8081/v1/transfers \
  -H "Idempotency-Key: xfer-$A-$B" \
  -d '{"from":"'"$A"'","to":"'"$B"'","amount":1000,"currency":"USD"}'

echo ""
echo "=========================================="
echo " 6. REPLAY TRANSFER (IDEMPOTENT CACHE TEST)"
echo "=========================================="
curl -s -i localhost:8081/v1/transfers \
  -H "Idempotency-Key: xfer-$A-$B" \
  -d '{"from":"'"$A"'","to":"'"$B"'","amount":1000,"currency":"USD"}'

echo ""
echo "=========================================="
echo " 7. BALANCES AFTER TRANSFER"
echo "=========================================="
echo "[Alice Balance] (Expected: 1500 cents / \$15.00):"
curl -s localhost:8081/v1/wallets/$A/balance | jq .
echo "[Bob Balance] (Expected: 1000 cents / \$10.00):"
curl -s localhost:8081/v1/wallets/$B/balance | jq .

echo ""
echo "=========================================="
echo " 8. OVERDRAFT REJECTION TEST (\$50.00 from Alice)"
echo "=========================================="
curl -s -i localhost:8081/v1/transfers \
  -H "Idempotency-Key: xfer-overdraft-$SUFFIX" \
  -d '{"from":"'"$A"'","to":"'"$B"'","amount":5000,"currency":"USD"}'

echo ""
echo "=========================================="
echo " 9. LEDGER ENTRIES FOR ALICE"
echo "=========================================="
curl -s localhost:8081/v1/wallets/$A/entries | jq .
