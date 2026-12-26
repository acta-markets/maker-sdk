// Package acta is the Go SDK for makers and vault operators on the Acta options RFQ venue.
//
// Connect starts a session that logs in, recovers state and reconnects. Read its events in one
// place, bind each RFQ with Session.BindRfq, sign with RfqBinding.SignQuote and send with
// Session.Quote. Frame.Decode reads a message into the struct named after it.
//
// Builder makes the instructions that move funds, and SendTransaction sends them. VaultTrader and
// VaultSwapper check the transactions that the venue builds for a vault before they sign them.
// VaultCapital processes a vault's deposits and withdrawals.
//
// The README has a sample for each of these.
package acta
