#!/usr/bin/env bash
set -uo pipefail

echo "=========================================="
echo " 1. HEALTH & READINESS CHECKS (:8082)"
echo "=========================================="
echo "[GET /healthz]"
curl -s localhost:8082/healthz | jq .
echo "[GET /readyz]"
curl -s localhost:8082/readyz | jq .

echo ""
echo "=========================================="
echo " 2. REGISTER NEW USER (/v1/auth/register)"
echo "=========================================="
EMAIL="alice-$(date +%s)@example.com"
PASS="super-secure-password-1234"
echo "Registering Email: $EMAIL"
USER_RES=$(curl -s -X POST localhost:8082/v1/auth/register \
  -H "Content-Type: application/json" \
  -d "{\"email\":\"$EMAIL\",\"password\":\"$PASS\"}")
echo "$USER_RES" | jq .
USER_ID=$(echo "$USER_RES" | jq -r .id)

echo ""
echo "=========================================="
echo " 3. LOGIN USER (/v1/auth/login)"
echo "=========================================="
LOGIN_RES=$(curl -s -X POST localhost:8082/v1/auth/login \
  -H "Content-Type: application/json" \
  -d "{\"email\":\"$EMAIL\",\"password\":\"$PASS\"}")
echo "$LOGIN_RES" | jq .
ACCESS_TOKEN=$(echo "$LOGIN_RES" | jq -r .access_token)
REFRESH_TOKEN=$(echo "$LOGIN_RES" | jq -r .refresh_token)

echo ""
echo "=========================================="
echo " 4. AUTHENTICATED REQUEST (/v1/auth/me)"
echo "=========================================="
echo "[With Valid JWT Bearer Token]:"
curl -s localhost:8082/v1/auth/me \
  -H "Authorization: Bearer $ACCESS_TOKEN" | jq .

echo ""
echo "[Without Bearer Token (Expect 401 unauthenticated)]:"
curl -s -i localhost:8082/v1/auth/me

echo ""
echo "=========================================="
echo " 5. ROTATE REFRESH TOKEN (/v1/auth/refresh)"
echo "=========================================="
REFRESH_RES=$(curl -s -X POST localhost:8082/v1/auth/refresh \
  -H "Content-Type: application/json" \
  -d "{\"refresh_token\":\"$REFRESH_TOKEN\"}")
echo "$REFRESH_RES" | jq .
NEW_ACCESS_TOKEN=$(echo "$REFRESH_RES" | jq -r .access_token)
NEW_REFRESH_TOKEN=$(echo "$REFRESH_RES" | jq -r .refresh_token)

echo ""
echo "=========================================="
echo " 6. TEST WITH ROTATED ACCESS TOKEN"
echo "=========================================="
curl -s localhost:8082/v1/auth/me \
  -H "Authorization: Bearer $NEW_ACCESS_TOKEN" | jq .

echo ""
echo "=========================================="
echo " 7. REFRESH TOKEN REUSE DETECTION (THEFT DEFENSE)"
echo "=========================================="
echo "Reusing old revoked refresh token (Expect 401):"
curl -s -i -X POST localhost:8082/v1/auth/refresh \
  -H "Content-Type: application/json" \
  -d "{\"refresh_token\":\"$REFRESH_TOKEN\"}"

echo ""
echo "=========================================="
echo " 8. LOGOUT (/v1/auth/logout)"
echo "=========================================="
curl -s -i -X POST localhost:8082/v1/auth/logout \
  -H "Content-Type: application/json" \
  -d "{\"refresh_token\":\"$NEW_REFRESH_TOKEN\"}"
