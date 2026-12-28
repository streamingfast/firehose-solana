package fetcher

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	bin "github.com/streamingfast/binary"
	"github.com/streamingfast/bstream"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/dstore"
	firecoreRPC "github.com/streamingfast/firehose-core/rpc"
	pbsol "github.com/streamingfast/firehose-solana/pb/sf/solana/type/v1"
	"go.uber.org/zap"
	"golang.org/x/exp/slices"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// MaxSupportedTransactionVersion caps the transaction versions getBlock is willing to
// return. It must not run ahead of what solana-go can decode: the RPC rejects a block
// containing a transaction newer than this cap, which is the failure we want, whereas a
// version solana-go cannot decode yields wrong account keys and instructions instead.
var MaxSupportedTransactionVersion = uint64(1)
var RewardsOpt = true

var GetBlockOpts = &rpc.GetBlockOpts{
	Commitment:                     rpc.CommitmentConfirmed,
	MaxSupportedTransactionVersion: &MaxSupportedTransactionVersion,
	Rewards:                        &RewardsOpt,
}

type fetchBlock func(ctx context.Context, requestedSlot uint64) (slot uint64, out *rpc.GetBlockResult, err error)

type RPCFetcher struct {
	rpcClients               *firecoreRPC.Clients[*rpc.Client]
	latestConfirmedSlot      uint64
	latestFinalizedSlot      uint64
	latestBlockRetryInterval time.Duration
	lastFetchAt              time.Time
	isMainnet                bool
	saveToFile               bool
	logger                   *zap.Logger
}

func NewRPC(latestBlockRetryInterval time.Duration, isMainnet bool, saveToFile bool, logger *zap.Logger) *RPCFetcher {
	f := &RPCFetcher{
		latestBlockRetryInterval: latestBlockRetryInterval,
		isMainnet:                isMainnet,
		logger:                   logger,
		saveToFile:               saveToFile,
	}
	return f
}

func (f *RPCFetcher) IsBlockAvailable(requestedSlot uint64) bool {
	f.logger.Info("checking if block is available", zap.Uint64("request_block_num", requestedSlot), zap.Uint64("latest_confirmed_slot", f.latestConfirmedSlot))
	return requestedSlot <= f.latestConfirmedSlot
}

func (f *RPCFetcher) FetchSortValue(ctx context.Context, client *rpc.Client) (sortValue uint64, err error) {
	num, err := client.GetSlot(ctx, rpc.CommitmentConfirmed)
	if err != nil {
		return 0, fmt.Errorf("fetching head block num: %w", err)
	}
	return num, nil
}

func (f *RPCFetcher) Fetch(ctx context.Context, client *rpc.Client, requestedSlot uint64) (b *pbbstream.Block, skipped bool, err error) {
	if f.isMainnet && requestedSlot >= 13334464 && requestedSlot <= 13334475 {
		// know issue fetching these blocks on mainnet, ugly but works
		return nil, true, nil
	}

	sleepDuration := time.Duration(0)

	for f.latestConfirmedSlot < requestedSlot {
		time.Sleep(sleepDuration)
		f.latestConfirmedSlot, err = client.GetSlot(ctx, rpc.CommitmentConfirmed)
		if err != nil {
			return nil, false, fmt.Errorf("fetching latestConfirmedSlot block num: %w", err)
		}

		f.logger.Info("got latest confirmed slot block", zap.Uint64("latest_confirmed_slot", f.latestConfirmedSlot), zap.Uint64("requested_block_num", requestedSlot))
		//
		if f.latestConfirmedSlot >= requestedSlot {
			break
		}
		sleepDuration = f.latestBlockRetryInterval
	}

	if f.latestFinalizedSlot < requestedSlot {
		f.latestFinalizedSlot, err = client.GetSlot(ctx, rpc.CommitmentFinalized)
		if err != nil {
			return nil, false, fmt.Errorf("fetching latest finalized Slot block num: %w", err)
		}
		f.logger.Info("got latest finalized slot block", zap.Uint64("latest_finalized_slot", f.latestFinalizedSlot), zap.Uint64("requested_block_num", requestedSlot))
	}

	f.logger.Info("fetcher fetching block", zap.Uint64("block_num", requestedSlot), zap.Uint64("latest_finalized_slot", f.latestFinalizedSlot), zap.Uint64("latest_confirmed_slot", f.latestConfirmedSlot))

	blockResult, skip, err := f.fetch(ctx, client, requestedSlot)
	if err != nil {
		return nil, false, fmt.Errorf("fetching block %d: %w", requestedSlot, err)
	}

	if skip {
		return nil, true, nil
	}

	if blockResult == nil {
		panic("blockResult is nil and skip is false. This should not happen.")
	}

	block, err := blockFromBlockResult(requestedSlot, f.latestFinalizedSlot, blockResult, f.isMainnet, f.logger)
	if err != nil {
		return nil, false, fmt.Errorf("decoding block %d: %w", requestedSlot, err)
	}

	if f.saveToFile {

		store, err := dstore.NewStore("file:///tmp/blocks", "dbin", "", false)
		if err != nil {
			return nil, false, fmt.Errorf("creating store: %w", err)
		}

		pipeRead, pipeWrite := io.Pipe()

		writeObjectErrChan := make(chan error)
		go func() {
			writeObjectErrChan <- store.WriteObject(ctx, fmt.Sprintf("%d", requestedSlot), pipeRead)
		}()

		blockWriter, err := bstream.NewDBinBlockWriter(pipeWrite)
		if err != nil {
			return nil, false, fmt.Errorf("write block factory: %w", err)
		}

		pipeWrite.CloseWithError(blockWriter.Write(block))

		err = <-writeObjectErrChan
		if err != nil {
			return nil, false, fmt.Errorf("storting block: %w", err)
		}
	}

	f.logger.Info("fetcher fetched block", zap.Uint64("block_num", requestedSlot), zap.String("block_hash", blockResult.Blockhash.String()), zap.Int("trx_count", len(blockResult.Transactions)))
	return block, false, nil
}

func (f *RPCFetcher) fetch(ctx context.Context, client *rpc.Client, requestedSlot uint64) (*rpc.GetBlockResult, bool, error) {
	f.logger.Info("calling GetBlockWithOptions", zap.String("endpoints", fmt.Sprintf("%s", client)))
	blockResult, err := client.GetBlockWithOpts(ctx, requestedSlot, GetBlockOpts)

	if err != nil {
		if rpcErr, ok := errors.AsType[*jsonrpc.RPCError](err); ok {

			if rpcErr.Code == -32009 || rpcErr.Code == -32007 {
				f.logger.Info("fetcher block was skipped", zap.Uint64("block_num", requestedSlot))
				return nil, true, nil
			}

			if rpcErr.Code == -32004 {
				return nil, false, fmt.Errorf("block not available %d", requestedSlot)
			}
		}

		return nil, false, fmt.Errorf("getting block %d: %w", requestedSlot, err)
	}

	return blockResult, false, nil
}

func blockFromBlockResult(slot uint64, finalizedSlot uint64, result *rpc.GetBlockResult, isMainnet bool, logger *zap.Logger) (*pbbstream.Block, error) {
	libNum := finalizedSlot

	if finalizedSlot > slot {
		libNum = result.ParentSlot
	}

	fixedPreviousBlockHash, fixedParentSlot := fixPreviousBlockHash(result, slot, isMainnet, logger)

	transactions, err := toPbTransactions(result.Transactions)
	if err != nil {
		return nil, fmt.Errorf("decoding transactions: %w", err)
	}

	var blockTime *pbsol.UnixTimestamp
	if result.BlockTime != nil {
		blockTime = pbsol.NewUnixTimestamp(result.BlockTime.Time())
	}

	var blockHeight *pbsol.BlockHeight
	if result.BlockHeight != nil {
		blockHeight = &pbsol.BlockHeight{
			BlockHeight: *result.BlockHeight,
		}
	}
	block := &pbsol.Block{
		PreviousBlockhash: fixedPreviousBlockHash,
		Blockhash:         result.Blockhash.String(),
		ParentSlot:        fixedParentSlot,
		Transactions:      transactions,
		Rewards:           toPBReward(result.Rewards),
		BlockTime:         blockTime,
		BlockHeight:       blockHeight,
		Slot:              slot,
	}

	payload, err := anypb.New(block)
	if err != nil {
		return nil, fmt.Errorf("unable to marshal block: %w", err)
	}

	var timeStamp *timestamppb.Timestamp
	if result.BlockTime != nil {
		timeStamp = timestamppb.New(result.BlockTime.Time())
	}
	pbBlock := &pbbstream.Block{
		Number:    slot,
		Id:        result.Blockhash.String(),
		ParentId:  fixedPreviousBlockHash,
		Timestamp: timeStamp,
		LibNum:    libNum,
		ParentNum: result.ParentSlot,
		Payload:   payload,
	}

	return pbBlock, nil

}

var blockToPatch = map[string]string{
	"2TLDT6Z3WJ5h5958BjdzMwmNGnVo3e4qcHyGBVgBPDm9": "FCgBdK9Fufcsdc9RGu5SwMwbCFiw4SxNnJzCpZTdNpDq",
	"AACrVjKzuvTLxmjC7Ktn5St1GkFHd9smvNHDf2dCPF5o": "4hkGhNnuuCFqD3w35KXJJvDyfkbSQHZgrUn7SKc7xy76",
	"Dp1h2oCTMisFbT2EVmpd8thzEZA59sHy5cVEWpnAW9nK": "AkKwmqftQux3tBPZMkHUFEG1ShRj86my3PtLcsXiPEhC",
	"3fDddQ4CMS1v2AQRhzTKoUV7bhUj7FnrrhgCR27sxbwL": "2hcGqX4YBiD5jcj3AvWCk2DNjN7gL8trnGVdBJ1bmHLw",
	"HSrRb3iwKJafacyaDGY3U1UTEcW8fnR6RKJeXbcnjjJL": "bFjEKnrEytyyfgfvPn46tXYMjqyERfq5yQW8wETMj5b",
	"4mjTfuxGqczLL2hHDsJc86Ni3GuiVHyRZ76xWzYEp1rd": "EWL4JSYcGNdgqEKc7LceGbSkLgLRvJPLxruXHaE5LBXz",
	"FexbnjDrAshJSGUETr8DoB8hUrVbmEe9frxZuZE3YLj6": "5HP9qtrjKkYQgqijkkRJJUYY3EunSYWi7vH8RRoqVE5B",
	"4kM9y9ucKjfoTmjt41Qn83xpZbBUgLDAbVfySKbyUcRD": "CAHggyj6n8ytmb5peziHDTaPyQGAjDuNRdBZhzNAPYUC",
	"GHpc3nirTs9fj95andWPw4QX4jwi3Uu4NLJEKbWJ5YmX": "A8p44eo3n9nEyaCv5Mfa77DfJky2m5i6XRdZwBAqADM8",
	"DhomkvG22nCYqwhoghtpsaoUsNwE3Sd5rP3uWDKk3dcd": "8CZuKdcphp4vs5emnNyPeguLLCtdCwyh4hmEy6XtZ9uo",
	"Hde6FztxXayXcySpHdtNGK9HJGoNGzmDPLreqv1ocQJr": "AC27cduJoqJu86ETpajJmrwktZko5epUr1ezfLhx1Vzt",
	"8VJJtvfTo5ixbEA4YyvuLiUQdi1x3fgeY78hhLohD9Dq": "77Wa7nyGcDJnY8wWhVWBAjzpxr3ovqH265ZpVjX6N4LA",
	"GnjK9dG91VpLkWPNFZwqv6Dyp6FSVtgTTgcZp1Fc8gbU": "AGuB4sQ2xBQ7qLxHAE1jEDbEQun76LRVPpbsU7TA2Ceu",
	"2p5J7RpEAcv7S1rFdubBd2Jsxk5A9gsPZPYEeZ3AFmPb": "37duR4zVdkmBDQf7nRbWwabzWdCTNY4YxrT7BXQCRnSz",
	"GyRKbxESPzwQgzY9HGKCahzyCoYE5LPcAeybL5JA43Cv": "6A7Thgk1sWmX5RhygsqxsVKzXyRJTtUVrYCz5fjZEb6x",
	"BXnB4SLEKHJiUeM6CShcQhG5kC5mXY6xmnzPYnU64sWH": "FyUTMMDb8u7jcQeuouoZ1JS72dbuqxeBvf8PFEZeXwBn",
	"BTFfa2oTTsCecqmj8JVn5gdpLazAh58mqJFHCkiLMKHF": "CQzukbEBmT9Kf2VCeW8oV7ASvRitZwcB4tVdwdm3VmGN",
	"7wwDCCNA9EfLiZQzzBZTZKPsJisWxVHNUbKkSWjmnaHg": "6UDRkQfuAHwtMyZVBi8ACoqk2HeumjhVBtGiLGfkwTMD",
	"C8qCiSUrvjAcGizHDDUHwCfYYZnqDb6tnzsg7XYBKCZ3": "GnN1RorTCy3DCzCJxZjPjSQZaX2JvFbF1g7dMCMMmCiB",
	"FBnxhciRnEKEtpwX7VRQLv55xCEmTHtRy7fEvjid2W8S": "A85UR6HfVfdNezrSBc7fQiNtbfZrYWXtEbjMuW3Mnqt7",
	"9WgaJZbYTD4WpTQnQtia87xbb9y3iqsdWJNVzcLG7rX9": "9YWWR5h3tPHKgm6ZpGAHisdeYGyjtNbwXiyLUvKzqP3H",
	"3BzDxbNwCgtCDdg74KC6LFnDJVAyJeqtSwKuFL4cufx9": "9d8LkjdgGxVJfB5PUnhFUr2r7w8hMmKeoEQg7Kg2jFiJ",
	"CKL5Pd6f85jtdrLibnbVtnY8VatS9rjBsX8ztD6wAfdj": "7uBfGie2UTW7sUfnZvvYbXi1y5BTUdUWTYhX2WxhYTSf",
	"7x3cd4zzTMn9ixa4unPN2UGi4ctU8qEpqVAwyC9dwvZe": "4VoUxo2RrJ1reriLMUzuA3VaKuGKqMszXY7KDt6i4cpP",
	"Goi3t9JjgDkyULZbM2TzE5QqHP1fPeMcHNaXNFBCBv1v": "HQEr9qcbUVBt2okfu755FdJvJrPYTSpzzmmyeWTj5oau",
	"6UFQveZ94DUKGbcLFoyayn1QwthVfD3ZqvrM2916pHCR": "7cLQx2cZvyKbGoMuutXEZ3peg3D21D5qbX19T5V1XEiK",
	"Fqbm7QvCTYnToXWcCw6nbkWhMmXx2Nv91LsXBrKraB43": "RfXUrekgajPSb1R4CGFJWNaHTnB6p53Tzert4gouj2u",
	"ABp9G2NaPzM6kQbeyZYCYgdzL8JN9AxSSbCQG2X1K9UF": "9F2C7TGqUpFu6krd8vQbUv64BskrneBSgY7U2QfrGx96",
	"ByUxmGuaT7iQS9qGS8on5xHRjiHXcGxvwPPaTGZXQyz7": "J6rRToKMK5DQDzVLqo7ibL3snwBYtqkYnRnQ7vXoUSEc",
	"FdDcjfaErqwgGdoZBSJWvMPHh7qd7jr7p9TpEht6AJvb": "V7euK9EAB5YLuQVyeEHynevUthkNPRbsvHHMoAHNnE2",
	"7xYBuK3myGxhx33xUVhohwjr4nELpTEBou1wc8rB4bqE": "HS2BL2FVkpr5HVaTsGSXLN8yQJ6h4kV6SuyekPRPZ9fK", // devnet block 391855925 , parent 923
	"AsuR5cPfVncxaJHS3Lq5rvVfe19P8Fzo7EmiqrDNwcnG": "5rKdbsGmhhVF9Nthcbp5jYJSY7BsLu2giPa9mYYn1A2v", // devnet block 391855936
	"4XtYuP72JSzLdpiUDeEU7DnaoVYEKpwKieTLVpqCzs8z": "5LGci4evGEzktJFCgBjxpLYwMKVo65J91KeJrptkfvhp", // devnet block 391855957, parent 391855952
	"Au8NJm8XjtLBwpbYVC71A5qgYf6ov6H43wvhrE1twc36": "2dRDJkNokwVPL5L3hhM2SearFNcairkAPd5mY8SFbAqu",
}

var parentSlotFix = map[string]uint64{
	"Au8NJm8XjtLBwpbYVC71A5qgYf6ov6H43wvhrE1twc36": 455406515,
}

func fixPreviousBlockHash(blockResult *rpc.GetBlockResult, slot uint64, isMainnet bool, logger *zap.Logger) (previousFixedBlockHash string, fixedParentSlot uint64) {
	if slot == 0 {
		return "", blockResult.ParentSlot
	}
	if isMainnet && slot == 1690557 {
		return "V7euK9EAB5YLuQVyeEHynevUthkNPRbsvHHMoAHNnE2", blockResult.ParentSlot
	}

	fixedParentSlot, ok := parentSlotFix[blockResult.Blockhash.String()]
	if !ok {
		fixedParentSlot = blockResult.ParentSlot
	}

	if prev, ok := blockToPatch[blockResult.Blockhash.String()]; ok {
		logger.Info("patching previous block hash", zap.String("block_hash", blockResult.Blockhash.String()), zap.String("previous_block_hash", prev))
		return prev, fixedParentSlot

	}
	return blockResult.PreviousBlockhash.String(), fixedParentSlot
}

func toPbTransactions(transactions []rpc.TransactionWithMeta) (out []*pbsol.ConfirmedTransaction, err error) {
	for _, transaction := range transactions {
		meta, err := toPbTransactionMeta(transaction.Meta)
		if err != nil {
			return nil, fmt.Errorf(`decoding transaction meta: %w`, err)
		}
		out = append(out, &pbsol.ConfirmedTransaction{
			Transaction: toPbTransaction(transaction.MustGetTransaction()),
			Meta:        meta,
		})
	}
	return
}

func toPbTransactionMeta(meta *rpc.TransactionMeta) (*pbsol.TransactionStatusMeta, error) {
	if meta == nil {
		return &pbsol.TransactionStatusMeta{}, nil
	}
	returnData := toPbReturnData(meta.ReturnData)

	innerInstructions := toPbInnerInstructions(meta.InnerInstructions)

	trxErr, err := toPbTransactionError(meta.Err)
	if err != nil {
		return nil, fmt.Errorf("encoding transaction error: %w", err)
	}

	return &pbsol.TransactionStatusMeta{
		Err:                     trxErr,
		Fee:                     meta.Fee,
		PreBalances:             meta.PreBalances,
		PostBalances:            meta.PostBalances,
		InnerInstructions:       innerInstructions,
		LogMessages:             meta.LogMessages,
		PreTokenBalances:        toPbTokenBalances(meta.PreTokenBalances),
		PostTokenBalances:       toPbTokenBalances(meta.PostTokenBalances),
		Rewards:                 toPBReward(meta.Rewards),
		LoadedWritableAddresses: toPbWritableAddresses(meta.LoadedAddresses.Writable),
		LoadedReadonlyAddresses: toPbReadonlyAddresses(meta.LoadedAddresses.ReadOnly),
		ReturnData:              returnData,
		ComputeUnitsConsumed:    meta.ComputeUnitsConsumed,
		CostUnits:               meta.CostUnits,
	}, nil
}

func toPbReturnData(data rpc.ReturnData) *pbsol.ReturnData {
	if len(data.Data.Content) == 0 {
		return nil
	}
	return &pbsol.ReturnData{
		ProgramId: data.ProgramId.Bytes(),
		Data:      data.Data.Content,
	}
}

func toPbReadonlyAddresses(readonlyAddresses solana.PublicKeySlice) [][]byte {
	var out [][]byte
	for _, readonlyAddresse := range readonlyAddresses {
		o := make([]byte, len(readonlyAddresse))
		copy(o, readonlyAddresse[:])
		out = append(out, o)
	}
	return out
}

func toPbWritableAddresses(writableAddresses solana.PublicKeySlice) [][]byte {
	var out [][]byte
	for _, writableAddresse := range writableAddresses {
		o := make([]byte, len(writableAddresse))
		copy(o, writableAddresse[:])
		out = append(out, o)
	}
	return out
}

func toPbTokenBalances(balances []rpc.TokenBalance) []*pbsol.TokenBalance {
	var out []*pbsol.TokenBalance

	for _, balance := range balances {
		var owner string
		if balance.Owner != nil {
			owner = balance.Owner.String()
		}

		var programId string
		if balance.ProgramId != nil && balance.ProgramId.String() != "11111111111111111111111111111111" {
			programId = balance.ProgramId.String()
		}

		out = append(out, &pbsol.TokenBalance{
			AccountIndex:  uint32(balance.AccountIndex),
			Mint:          balance.Mint.String(),
			UiTokenAmount: toPbUiTokenAmount(balance.UiTokenAmount),
			Owner:         owner,
			ProgramId:     programId,
		})
	}
	return out
}

func toPbUiTokenAmount(amount *rpc.UiTokenAmount) *pbsol.UiTokenAmount {
	if amount == nil {
		return nil
	}
	uiAmount := float64(0)
	if amount.UiAmount != nil {
		uiAmount = *amount.UiAmount
	}
	return &pbsol.UiTokenAmount{
		UiAmount:       uiAmount,
		Decimals:       uint32(amount.Decimals),
		Amount:         amount.Amount,
		UiAmountString: amount.UiAmountString,
	}
}

func toPbInnerInstructions(instructions []rpc.InnerInstruction) []*pbsol.InnerInstructions {
	var out []*pbsol.InnerInstructions
	for _, instruction := range instructions {
		out = append(out, &pbsol.InnerInstructions{
			Index:        uint32(instruction.Index),
			Instructions: compileInstructionsToPbInnerInstructionArray(instruction.Instructions),
		})
	}
	return out
}

func compileInstructionsToPbInnerInstructionArray(instructions []rpc.CompiledInstruction) (out []*pbsol.InnerInstruction) {
	for _, compiledInstruction := range instructions {

		var accounts []byte
		for _, account := range compiledInstruction.Accounts {
			if account > math.MaxUint8 {
				panic("received instruction with account index greater then 256")
			}
			accounts = append(accounts, byte(account))
		}

		out = append(out, &pbsol.InnerInstruction{
			ProgramIdIndex: uint32(compiledInstruction.ProgramIDIndex),
			Accounts:       accounts,
			Data:           compiledInstruction.Data,
			StackHeight:    toStackHeight(compiledInstruction.StackHeight),
		})
	}
	return
}

func toStackHeight(stackHeight uint16) *uint32 {
	if stackHeight == 0 {
		return nil
	}
	s := uint32(stackHeight)
	return &s
}

func toPbTransactionError(e any) (*pbsol.TransactionError, error) {
	if e == nil {
		return nil, nil
	}

	txErr := MustNewTransactionError(e)
	buf := bytes.NewBuffer(nil)
	encoder := bin.NewEncoder(buf)
	err := txErr.Encode(encoder)
	if err != nil {
		return nil, err
	}
	return &pbsol.TransactionError{
		Err: buf.Bytes(),
	}, nil
}

func toPbTransaction(transaction *solana.Transaction) *pbsol.Transaction {
	return &pbsol.Transaction{
		Signatures: toPbSignatures(transaction.Signatures),
		Message:    toPbMessage(transaction.Message),
	}

}

func toPbMessage(message solana.Message) *pbsol.Message {
	return &pbsol.Message{
		Header:              toPbMessageHeader(message.Header),
		AccountKeys:         toPbAccountKeys(message.AccountKeys),
		RecentBlockhash:     message.RecentBlockhash[:],
		Instructions:        toPbInstructions(message.Instructions),
		Versioned:           message.IsVersioned(),
		Version:             toPbMessageVersion(message.GetVersion()),
		AddressTableLookups: toPbAddressTableLookups(message.AddressTableLookups),
		TransactionConfig:   toPbTransactionConfig(message.TransactionConfig),
	}
}

// toPbTransactionConfig maps the compute budget a v1 message carries inline. Legacy and
// v0 messages leave it empty and request the same settings through ComputeBudget program
// instructions instead, so they map to nil.
func toPbTransactionConfig(config solana.TransactionConfig) *pbsol.TransactionConfig {
	if config.IsEmpty() {
		return nil
	}
	return &pbsol.TransactionConfig{
		PriorityFee:                 config.PriorityFee,
		ComputeUnitLimit:            config.ComputeUnitLimit,
		LoadedAccountsDataSizeLimit: config.LoadedAccountsDataSizeLimit,
		HeapSize:                    config.HeapSize,
	}
}

// toPbMessageVersion maps a decoded message version onto the transaction version as it
// appears on the wire. A legacy message carries no version prefix and maps to nil.
// solana.MessageVersion numbers legacy first, so a versioned message's wire version is
// its constant minus one: MessageVersionV0 is 1 and gives wire version 0.
func toPbMessageVersion(version solana.MessageVersion) *uint32 {
	if version == solana.MessageVersionLegacy {
		return nil
	}
	wireVersion := uint32(version) - 1
	return &wireVersion
}

func toPbInstructions(instructions []solana.CompiledInstruction) []*pbsol.CompiledInstruction {
	var out []*pbsol.CompiledInstruction
	for _, instruction := range instructions {
		var accounts []byte
		for _, account := range instruction.Accounts {
			if account > math.MaxUint8 {
				panic("received instruction with account index greater then 256")
			}
			accounts = append(accounts, byte(account))
		}
		out = append(out, &pbsol.CompiledInstruction{
			ProgramIdIndex: uint32(instruction.ProgramIDIndex),
			Accounts:       accounts,
			Data:           instruction.Data,
		})
	}
	return out
}

func toPbAddressTableLookups(addressTableLookups solana.MessageAddressTableLookupSlice) (out []*pbsol.MessageAddressTableLookup) {
	for _, addressTableLookup := range addressTableLookups {
		o := make([]byte, len(addressTableLookup.AccountKey))
		copy(o, addressTableLookup.AccountKey[:])

		out = append(out, &pbsol.MessageAddressTableLookup{
			AccountKey:      o,
			WritableIndexes: addressTableLookup.WritableIndexes,
			ReadonlyIndexes: addressTableLookup.ReadonlyIndexes,
		})
	}
	return
}

func toPbAccountKeys(accountKeys []solana.PublicKey) (out [][]byte) {
	for _, accountKey := range accountKeys {
		a := make([]byte, len(accountKey))
		copy(a, accountKey[:])
		out = append(out, a)
	}
	return
}

func toPbMessageHeader(header solana.MessageHeader) *pbsol.MessageHeader {
	return &pbsol.MessageHeader{
		NumRequiredSignatures:       uint32(header.NumRequiredSignatures),
		NumReadonlySignedAccounts:   uint32(header.NumReadonlySignedAccounts),
		NumReadonlyUnsignedAccounts: uint32(header.NumReadonlyUnsignedAccounts),
	}
}

func toPbSignatures(signatures []solana.Signature) (out [][]byte) {
	for _, signature := range signatures {
		s := make([]byte, len(signature))
		copy(s, signature[:])

		out = append(out, s)
	}
	return
}

func toPBReward(rewards []rpc.BlockReward) (out []*pbsol.Reward) {
	for _, r := range rewards {
		reward := &pbsol.Reward{
			Pubkey:      r.Pubkey.String(),
			Lamports:    r.Lamports,
			PostBalance: r.PostBalance,
			RewardType:  toPBRewardType(r.RewardType),
		}
		// a zero commission is left empty, like the geyser plugin does
		if r.Commission != nil && *r.Commission != 0 {
			reward.Commission = strconv.Itoa(int(*r.Commission))
		}
		out = append(out, reward)

	}

	// RPC endpoints don't agree on the order of rewards, so sort them. Many rewards share the same
	// lamports (often 0), so break ties on the pubkey: the order is the same however often, and from
	// whichever endpoint, a block is fetched.
	slices.SortFunc(out, func(a, b *pbsol.Reward) int {
		if c := cmp.Compare(a.Lamports, b.Lamports); c != 0 {
			return c
		}
		return cmp.Compare(a.Pubkey, b.Pubkey)
	})

	return
}

// not yet declared in the solana-go rpc package
const (
	rewardTypeDeactivatedStake    = rpc.RewardType("DeactivatedStake")
	rewardTypeVATDebit            = rpc.RewardType("VATDebit")
	rewardTypeBlockRevenueSharing = rpc.RewardType("BlockRevenueSharing")
)

func toPBRewardType(rewardType rpc.RewardType) pbsol.RewardType {
	switch rewardType {
	case rpc.RewardTypeFee:
		return pbsol.RewardType_Fee
	case rpc.RewardTypeRent:
		return pbsol.RewardType_Rent
	case rpc.RewardTypeVoting:
		return pbsol.RewardType_Voting
	case rpc.RewardTypeStaking:
		return pbsol.RewardType_Staking
	case rewardTypeDeactivatedStake:
		return pbsol.RewardType_DeactivatedStake
	case rewardTypeVATDebit:
		return pbsol.RewardType_VATDebit
	case rewardTypeBlockRevenueSharing:
		return pbsol.RewardType_BlockRevenueSharing
	case "":
		return pbsol.RewardType_Unspecified
	default:
		panic(fmt.Errorf("unsupported reward type %q", rewardType))
	}
}
