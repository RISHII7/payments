package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"time"

	walletv1 "github.com/RISHII7/payments/gen/wallet/v1"
	"github.com/RISHII7/payments/internal/auth"
	"github.com/RISHII7/payments/internal/platform/authn"
	"github.com/RISHII7/payments/internal/wallet/walletclient"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func main() {
	fmt.Println("==================================================")
	fmt.Println("🚀 COMPREHENSIVE LIVE END-TO-END VERIFICATION")
	fmt.Println("==================================================")

	// --- 1. HTTP HEALTH & READINESS ---
	fmt.Println("\n--- 1. HTTP Probes (:8081) ---")
	getOK("http://localhost:8081/healthz")
	getOK("http://localhost:8081/readyz")

	// --- 2. CREATE WALLETS VIA HTTP ---
	fmt.Println("\n--- 2. Create Wallets via HTTP ---")
	aliceOwner := uuid.NewString()
	bobOwner := uuid.NewString()

	aliceID := createWallet(aliceOwner, "USD")
	bobID := createWallet(bobOwner, "USD")
	fmt.Printf("✅ Wallet Alice: %s (owner: %s)\n", aliceID, aliceOwner)
	fmt.Printf("✅ Wallet Bob:   %s (owner: %s)\n", bobID, bobOwner)

	// --- 3. DEPOSIT VIA HTTP WITH IDEMPOTENCY ---
	fmt.Println("\n--- 3. Deposit $100.00 via HTTP with Idempotency ---")
	depKey := "dep-" + uuid.NewString()
	depositHTTP(aliceID, 10000, "USD", depKey, false)
	fmt.Println("✅ First deposit succeeded ($100.00)")

	// Replay deposit
	depositHTTP(aliceID, 10000, "USD", depKey, true)
	fmt.Println("✅ Deposit replayed idempotently (no double credit)")

	// Verify HTTP Balance
	balAlice := getBalanceHTTP(aliceID)
	if balAlice != 10000 {
		fatalf("Alice balance = %d, want 10000", balAlice)
	}
	fmt.Printf("✅ Alice balance verified: %d cents ($100.00)\n", balAlice)

	// --- 4. gRPC HEALTH & REFLECTION ---
	fmt.Println("\n--- 4. gRPC Probes (:9081) ---")
	conn, err := grpc.NewClient("localhost:9081", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		fatalf("grpc dial: %v", err)
	}
	defer conn.Close()

	healthClient := healthpb.NewHealthClient(conn)
	hResp, err := healthClient.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || hResp.Status != healthpb.HealthCheckResponse_SERVING {
		fatalf("gRPC health = %v, %v; want SERVING", hResp, err)
	}
	fmt.Println("✅ gRPC Health Check: SERVING")

	// --- 5. gRPC AUTHENTICATION ENFORCEMENT ---
	fmt.Println("\n--- 5. gRPC Auth Interceptor Testing ---")
	bareClient, err := walletclient.New("localhost:9081", 5*time.Second)
	if err != nil {
		fatalf("walletclient: %v", err)
	}
	defer bareClient.Close()

	// Call GetWallet without token -> must fail with Unauthenticated
	_, err = bareClient.GetWallet(context.Background(), &walletv1.GetWalletRequest{WalletId: aliceID})
	if status.Code(err) != codes.Unauthenticated {
		fatalf("GetWallet without token code = %s, want Unauthenticated", status.Code(err))
	}
	fmt.Println("✅ Unauthenticated gRPC call correctly rejected with codes.Unauthenticated")

	// Call GetWallet with malformed token
	badCtx := authn.WithToken(context.Background(), "invalid-token-here")
	_, err = bareClient.GetWallet(badCtx, &walletv1.GetWalletRequest{WalletId: aliceID})
	if status.Code(err) != codes.Unauthenticated {
		fatalf("GetWallet with bad token code = %s, want Unauthenticated", status.Code(err))
	}
	fmt.Println("✅ Malformed token correctly rejected with codes.Unauthenticated")

	// --- 6. AUTHENTICATED gRPC CALLS ---
	fmt.Println("\n--- 6. Authenticated gRPC Operations ---")
	privKey, err := auth.ReadPrivateKey("secrets/auth_ed25519.pem")
	if err != nil {
		fatalf("read signing key: %v", err)
	}
	signer := auth.NewSigner(privKey, 15*time.Minute)
	callerID := uuid.New()
	token, err := signer.Issue(callerID, time.Now())
	if err != nil {
		fatalf("issue token: %v", err)
	}
	authCtx := authn.WithToken(context.Background(), token)

	// gRPC GetWallet
	wResp, err := bareClient.GetWallet(authCtx, &walletv1.GetWalletRequest{WalletId: aliceID})
	if err != nil {
		fatalf("GetWallet: %v", err)
	}
	fmt.Printf("✅ gRPC GetWallet: ID=%s, Currency=%s, CreatedAt=%s\n",
		wResp.Wallet.Id, wResp.Wallet.Currency, wResp.Wallet.CreateTime.AsTime().Format(time.RFC3339))

	// gRPC GetBalance
	bResp, err := bareClient.GetBalance(authCtx, &walletv1.GetBalanceRequest{WalletId: aliceID})
	if err != nil {
		fatalf("GetBalance: %v", err)
	}
	if bResp.Balance.AmountMinor != 10000 {
		fatalf("gRPC balance = %d, want 10000", bResp.Balance.AmountMinor)
	}
	fmt.Printf("✅ gRPC GetBalance: %d cents ($%0.2f %s)\n",
		bResp.Balance.AmountMinor, float64(bResp.Balance.AmountMinor)/100, bResp.Balance.Currency)

	// --- 7. gRPC TRANSFER WITH IDEMPOTENCY & OVERDRAFT ---
	fmt.Println("\n--- 7. gRPC Transfer ($35.00 Alice -> Bob) ---")
	xferKey := "grpc-xfer-" + uuid.NewString()
	xferReq := &walletv1.TransferRequest{
		IdempotencyKey: xferKey,
		FromWalletId:   aliceID,
		ToWalletId:     bobID,
		Amount:         &walletv1.Money{AmountMinor: 3500, Currency: "USD"},
	}

	trResp, err := bareClient.Transfer(authCtx, xferReq)
	if err != nil {
		fatalf("Transfer: %v", err)
	}
	fmt.Printf("✅ gRPC Transfer succeeded! TransactionID: %s, Amount: %d %s\n",
		trResp.TransactionId, trResp.Amount.AmountMinor, trResp.Amount.Currency)

	// Replay transfer with same key -> verify idempotent-replayed metadata
	var replayMD metadata.MD
	trReplay, err := bareClient.Transfer(authCtx, xferReq, grpc.Header(&replayMD))
	if err != nil || trReplay.TransactionId != trResp.TransactionId {
		fatalf("Transfer replay = %v, %v; want tx %s", trReplay, err, trResp.TransactionId)
	}
	if !slices.Equal(replayMD.Get("idempotent-replayed"), []string{"true"}) {
		fatalf("missing idempotent-replayed metadata: %v", replayMD)
	}
	fmt.Println("✅ gRPC Transfer replayed idempotently with metadata [idempotent-replayed: true]")

	// Overdraft test: try to transfer $200.00 from Alice (who only has $65.00 left)
	overdraftReq := &walletv1.TransferRequest{
		IdempotencyKey: "overdraft-" + uuid.NewString(),
		FromWalletId:   aliceID,
		ToWalletId:     bobID,
		Amount:         &walletv1.Money{AmountMinor: 20000, Currency: "USD"},
	}
	_, err = bareClient.Transfer(authCtx, overdraftReq)
	if status.Code(err) != codes.FailedPrecondition {
		fatalf("Overdraft code = %s, want FailedPrecondition", status.Code(err))
	}
	fmt.Println("✅ Overdraft transfer ($200.00) correctly rejected with codes.FailedPrecondition (insufficient_funds)")

	// --- 8. VERIFY FINAL BALANCES VIA gRPC ---
	fmt.Println("\n--- 8. Final Balance Auditing ---")
	aliceFinal, _ := bareClient.GetBalance(authCtx, &walletv1.GetBalanceRequest{WalletId: aliceID})
	bobFinal, _ := bareClient.GetBalance(authCtx, &walletv1.GetBalanceRequest{WalletId: bobID})

	if aliceFinal.Balance.AmountMinor != 6500 {
		fatalf("Alice final balance = %d, want 6500", aliceFinal.Balance.AmountMinor)
	}
	if bobFinal.Balance.AmountMinor != 3500 {
		fatalf("Bob final balance = %d, want 3500", bobFinal.Balance.AmountMinor)
	}
	fmt.Printf("✅ Alice Final Balance: %d cents ($65.00)\n", aliceFinal.Balance.AmountMinor)
	fmt.Printf("✅ Bob Final Balance:   %d cents ($35.00)\n", bobFinal.Balance.AmountMinor)

	fmt.Println("\n==================================================")
	fmt.Println("🎉 ALL TESTS PASSED! SERVICE IS 100% HEALTHY & READY!")
	fmt.Println("==================================================")
}

func getOK(url string) {
	resp, err := http.Get(url)
	if err != nil {
		fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatalf("GET %s status = %d, want 200", url, resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	fmt.Printf("✅ GET %s: %s\n", url, string(body))
}

func createWallet(ownerID, currency string) string {
	payload, _ := json.Marshal(map[string]string{"owner_id": ownerID, "currency": currency})
	resp, err := http.Post("http://localhost:8081/v1/wallets", "application/json", bytes.NewReader(payload))
	if err != nil {
		fatalf("create wallet: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		fatalf("create wallet status = %d: %s", resp.StatusCode, string(b))
	}
	var res struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&res)
	return res.ID
}

func depositHTTP(walletID string, amount int64, currency, key string, wantReplay bool) {
	payload, _ := json.Marshal(map[string]any{"amount": amount, "currency": currency})
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://localhost:8081/v1/wallets/%s/deposits", walletID), bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fatalf("deposit: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		fatalf("deposit status = %d: %s", resp.StatusCode, string(b))
	}
	if wantReplay {
		if resp.Header.Get("Idempotent-Replayed") != "true" {
			fatalf("expected Idempotent-Replayed: true header on deposit replay")
		}
	}
}

func getBalanceHTTP(walletID string) int64 {
	resp, err := http.Get(fmt.Sprintf("http://localhost:8081/v1/wallets/%s/balance", walletID))
	if err != nil {
		fatalf("get balance: %v", err)
	}
	defer resp.Body.Close()
	var res struct {
		Balance struct {
			Amount int64 `json:"amount"`
		} `json:"balance"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&res)
	return res.Balance.Amount
}

func fatalf(format string, args ...any) {
	fmt.Printf("❌ FATAL: "+format+"\n", args...)
	os.Exit(1)
}
