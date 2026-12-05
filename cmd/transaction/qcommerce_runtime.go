package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
)

func loadQCommerceOTPOptions(lookup func(string) (string, bool), sink qcommercedispatch.CustomerOTPSink) (qcommercedispatch.Options, error) {
	options := qcommercedispatch.Options{CustomerSink: sink}
	path, _ := lookup("QCOMMERCE_OTP_KEYRING_FILE")
	path = strings.TrimSpace(path)
	if path == "" {
		return options, nil
	}
	raw, err := readRegularFile(path, 16384)
	if err != nil {
		return options, errors.New("delivery-code key ring is unavailable")
	}
	var input struct {
		CurrentKeyID string            `json:"current_key_id"`
		Keys         map[string]string `json:"keys"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || len(input.Keys) < 1 || len(input.Keys) > 8 {
		return options, errors.New("invalid delivery-code key ring")
	}
	options.Keys = map[string][]byte{}
	for id, encoded := range input.Keys {
		key, e := base64.StdEncoding.Strict().DecodeString(encoded)
		if !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`).MatchString(id) || e != nil || len(key) != 32 {
			return qcommercedispatch.Options{}, errors.New("invalid delivery-code key ring")
		}
		options.Keys[id] = key
	}
	if options.Keys[input.CurrentKeyID] == nil {
		return qcommercedispatch.Options{}, errors.New("current delivery-code key is unavailable")
	}
	options.CurrentKeyID = input.CurrentKeyID
	return options, nil
}

type qcommerceDispatchWork interface {
	ProcessReady(context.Context, int) (int, error)
	ProcessCustomerOTPNotifications(context.Context, int) (int, error)
	ProcessOffers(context.Context, int) (int, error)
}

type qcommerceOfferNotificationWork interface {
	ProcessQCommerceOfferNotifications(context.Context, fulfillment.QCommerceOfferSink, int) (int, error)
}

func qcommerceDispatchLoop(ctx context.Context, logger *slog.Logger, dispatch qcommerceDispatchWork, tasks qcommerceOfferNotificationWork, sink fulfillment.QCommerceOfferSink, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		for _, run := range []func(context.Context) (int, error){
			func(ctx context.Context) (int, error) { return dispatch.ProcessReady(ctx, 20) },
			func(ctx context.Context) (int, error) { return dispatch.ProcessCustomerOTPNotifications(ctx, 20) },
			func(ctx context.Context) (int, error) { return dispatch.ProcessOffers(ctx, 20) },
			func(ctx context.Context) (int, error) { return tasks.ProcessQCommerceOfferNotifications(ctx, sink, 20) },
		} {
			if ctx.Err() != nil {
				return
			}
			op, cancel := context.WithTimeout(ctx, 45*time.Second)
			_, err := run(op)
			cancel()
			if err != nil && ctx.Err() == nil && !errors.Is(err, qcommercedispatch.ErrUnavailable) && !errors.Is(err, fulfillment.ErrSourceUnavailable) {
				logger.Warn("warehouse dispatch work will retry")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
