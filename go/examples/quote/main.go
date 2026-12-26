// Quote every RFQ at a fixed price. Replace myPrice with your own model.
//
//	ACTA_KEYPAIR=maker.json ACTA_MAKER_OWNER=<pubkey> go run ./examples/quote
package main

import (
	"cmp"
	"context"
	"log"
	"os"
	"os/signal"
	"time"

	acta "github.com/acta-markets/maker-sdk/go"
	"github.com/gagliardetto/solana-go"
)

const hold = 180 * time.Second

// myPrice is in quote tokens per underlying token, positive when the taker pays.
func myPrice(terms acta.Terms) (float64, bool) {
	leg, single := terms.PhysicalSingle()
	premium := 0.01 * float64(leg.Strike) / acta.PriceScale
	return float64(leg.Ratio) * premium, single
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	signer, err := acta.SignerFromFile(os.Getenv("ACTA_KEYPAIR"))
	if err != nil {
		log.Fatal(err)
	}
	owner, err := solana.PublicKeyFromBase58(os.Getenv("ACTA_MAKER_OWNER"))
	if err != nil {
		log.Fatal(err)
	}
	session, err := acta.Connect(ctx, acta.Config{
		URL: cmp.Or(os.Getenv("ACTA_URL"), acta.DevnetAPI), Signer: signer, MakerOwner: owner,
	})
	if err != nil {
		log.Fatal(err)
	}
	nonces := acta.NewNonceGenerator()
	for event := range session.Events() {
		switch event := event.(type) {
		case acta.Ready:
			log.Println("ready, epoch", event.Epoch)
		case acta.Disconnected:
			log.Println("reconnecting:", event.Reason)
		case acta.Gap:
			log.Println("messages were lost; read your quotes again")
		case acta.Frame:
			switch event.Type {
			case "QuoteUpdate":
				var update acta.QuoteUpdate
				if err := event.Decode(&update); err != nil {
					log.Println("skipped:", err)
					continue
				}
				log.Println("quote", update.OrderID, update.State.Type)
			case "RfqBroadcast":
				if err := quote(ctx, session, event, signer, owner, nonces.Next()); err != nil {
					log.Println("skipped:", err)
				}
			}
		}
	}
	if err := session.Err(); err != nil {
		log.Println("session ended:", err)
	}
}

func quote(
	ctx context.Context, session *acta.Session, frame acta.Frame, signer acta.Signer,
	owner solana.PublicKey, nonce uint64,
) error {
	epoch, ready := session.Epoch()
	if !ready {
		return acta.ErrNotReady
	}
	rfq, err := session.BindRfq(ctx, frame)
	if err != nil {
		return err
	}
	fair, wanted := myPrice(rfq.Rfq.Terms)
	if !wanted {
		return nil
	}
	price, err := acta.PriceFromFloat(fair, acta.Ceil)
	if err != nil {
		return err
	}
	signed, err := rfq.SignQuote(ctx, signer, acta.QuoteParams{
		Price:      price,
		ValidUntil: time.Now().Add(hold).Unix(),
		Nonce:      nonce,
		MakerOwner: owner,
		Window:     session.Window(),
	})
	if err != nil {
		return err
	}
	return session.Quote(ctx, signed, epoch)
}
