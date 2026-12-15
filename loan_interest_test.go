package main

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCalculateMonthlyInterestUsesMinorUnits(t *testing.T) {
	got, err := calculateMonthlyInterest(120000, 1200)
	if err != nil { t.Fatal(err) }
	if got != 1200 { t.Fatalf("interest=%d want 1200", got) }
	got, err = calculateMonthlyInterest(1, 1)
	if err != nil { t.Fatal(err) }
	if got != 0 { t.Fatalf("rounded interest=%d want 0", got) }
	if _, err = calculateMonthlyInterest(1, -1); err == nil { t.Fatal("expected negative rate to fail") }
}

func TestAllocateLoanRepaymentPaysInterestFirst(t *testing.T) {
	interest, principal, err := allocateLoanRepayment(2000, 10000, 1200)
	if err != nil { t.Fatal(err) }
	if interest != 1200 || principal != 800 { t.Fatalf("allocation interest=%d principal=%d", interest, principal) }
	if _, _, err = allocateLoanRepayment(12001, 10000, 2000); err == nil { t.Fatal("expected overpayment to fail") }
}

func TestLoanInterestAccrualAndRepayment(t *testing.T) {
	store, err := openStore(filepath.Join(t.TempDir(), "loan-interest.jsonl"))
	if err != nil { t.Fatal(err) }
	defer store.file.Close()

	wallet := Account{ID:"wallet_interest", Name:"Interest wallet", Currency:"KES", Kind:"liability", NormalSide:"credit", CreatedAt:time.Now().UTC()}
	loan := Loan{ID:"loan_interest", AccountID:wallet.ID, Principal:120000, AnnualRateBPS:1200, Months:12, Outstanding:120000, Status:"active", CreatedAt:time.Now().UTC()}
	disbursement := Transaction{ID:"txn_loan_interest", Type:"loan_disbursement", Reference:loan.ID, Currency:"KES", Amount:120000,
		Entries:[]Entry{{AccountID:"system:loans:KES", Currency:"KES", Debit:120000}, {AccountID:wallet.ID, Currency:"KES", Credit:120000}}, CreatedAt:time.Now().UTC()}
	if err = store.append(Event{Kind:"account", Account:&wallet}); err != nil { t.Fatal(err) }
	if err = store.append(Event{Kind:"loan_disbursement", Tx:&disbursement, Loan:&loan, IdempotencyKey:"loan-interest-disbursement"}); err != nil { t.Fatal(err) }
	server := &Server{store:store}

	accrue := httptest.NewRequest("POST", "/loans/accrue-interest", strings.NewReader(`{"loan_id":"loan_interest","period":"2026-01"}`))
	accrue.Header.Set("Idempotency-Key", "loan-interest-2026-01")
	accrueRR := httptest.NewRecorder()
	server.loanAccrueInterest(accrueRR, accrue)
	if accrueRR.Code != 201 { t.Fatalf("accrual status=%d body=%s", accrueRR.Code, accrueRR.Body.String()) }
	if got := store.loans[loan.ID].InterestOutstanding; got != 1200 { t.Fatalf("interest outstanding=%d want 1200", got) }

	duplicatePeriod := httptest.NewRequest("POST", "/loans/accrue-interest", strings.NewReader(`{"loan_id":"loan_interest","period":"2026-01"}`))
	duplicatePeriod.Header.Set("Idempotency-Key", "loan-interest-duplicate-period")
	duplicateRR := httptest.NewRecorder()
	server.loanAccrueInterest(duplicateRR, duplicatePeriod)
	if duplicateRR.Code != 409 { t.Fatalf("duplicate period status=%d want 409", duplicateRR.Code) }

	repay := httptest.NewRequest("POST", "/loans/repay", strings.NewReader(`{"loan_id":"loan_interest","amount_minor":2000}`))
	repay.Header.Set("Idempotency-Key", "loan-interest-repayment")
	repayRR := httptest.NewRecorder()
	server.loanRepay(repayRR, repay)
	if repayRR.Code != 201 { t.Fatalf("repayment status=%d body=%s", repayRR.Code, repayRR.Body.String()) }
	updated := store.loans[loan.ID]
	if updated.InterestOutstanding != 0 || updated.Outstanding != 119200 || updated.Status != "active" {
		t.Fatalf("unexpected loan after repayment: %+v", updated)
	}
	if got := store.balance(wallet.ID); got != 118000 { t.Fatalf("wallet balance=%d want 118000", got) }

	if err = store.file.Sync(); err != nil { t.Fatal(err) }
	store.file.Close()
	recovered, err := openStore(filepath.Join(filepath.Dir(store.file.Name()), "loan-interest.jsonl"))
	if err != nil { t.Fatal(err) }
	defer recovered.file.Close()
	if got := recovered.loans[loan.ID].Outstanding; got != 119200 { t.Fatalf("recovered principal=%d want 119200", got) }
	if got := recovered.loans[loan.ID].InterestOutstanding; got != 0 { t.Fatalf("recovered interest=%d want 0", got) }
}
