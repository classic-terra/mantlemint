// Command tmprobe asks one question: can a tendermint 0.34 node peer with
// today's cometbft 0.38 Terra Classic network, and fetch a block from it?
//
// If it can, era binaries can fetch their own blocks over p2p and there is no
// need to split acquisition from execution.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/tendermint/tendermint/config"
	"github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/p2p/conn"
	bcproto "github.com/tendermint/tendermint/proto/tendermint/blockchain"
	tmversion "github.com/tendermint/tendermint/version"
)

const blockchainChannel = byte(0x40)

func main() {
	var (
		chainID  = flag.String("chain-id", "columbus-5", "network to join")
		peers    = flag.String("peers", "", "comma-separated id@host:port persistent peers")
		laddr    = flag.String("laddr", "tcp://0.0.0.0:26658", "listen address")
		home     = flag.String("home", "tmprobe", "directory for node_key.json")
		want     = flag.Int64("height", 0, "request this block height once a peer reports it can serve it")
		duration = flag.Duration("duration", 4*time.Minute, "how long to run")
	)
	flag.Parse()

	fmt.Printf("tendermint version: P2P=%d Block=%d\n", tmversion.P2PProtocol, tmversion.BlockProtocol)

	if err := os.MkdirAll(*home, 0o700); err != nil {
		fatal("home: %v", err)
	}
	nodeKey, err := p2p.LoadOrGenNodeKey(*home + "/node_key.json")
	if err != nil {
		fatal("node key: %v", err)
	}

	cfg := config.DefaultP2PConfig()
	cfg.ListenAddress = *laddr
	cfg.PersistentPeers = *peers
	cfg.PexReactor = false
	cfg.AllowDuplicateIP = true

	nodeInfo := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(tmversion.P2PProtocol, tmversion.BlockProtocol, 0),
		DefaultNodeID:   nodeKey.ID(),
		ListenAddr:      *laddr,
		Network:         *chainID,
		Version:         tmversion.TMCoreSemVer,
		Channels:        []byte{blockchainChannel},
		Moniker:         "tmprobe",
		Other:           p2p.DefaultNodeInfoOther{TxIndex: "off", RPCAddress: ""},
	}
	if err := nodeInfo.Validate(); err != nil {
		fatal("node info: %v", err)
	}

	logger := log.NewFilter(log.NewTMLogger(log.NewSyncWriter(os.Stdout)), log.AllowInfo())
	transport := p2p.NewMultiplexTransport(nodeInfo, *nodeKey, p2p.MConnConfig(cfg))
	sw := p2p.NewSwitch(cfg, transport)
	sw.SetLogger(logger.With("module", "p2p"))
	sw.SetNodeInfo(nodeInfo)
	sw.SetNodeKey(nodeKey)

	r := &probe{want: *want, seen: map[p2p.ID]string{}}
	r.BaseReactor = *p2p.NewBaseReactor("PROBE", r)
	sw.AddReactor("PROBE", r)

	addr, err := p2p.NewNetAddressString(p2p.IDAddressString(nodeKey.ID(), cfg.ListenAddress))
	if err != nil {
		fatal("listen addr: %v", err)
	}
	if err := transport.Listen(*addr); err != nil {
		fatal("listen: %v", err)
	}

	list := splitAndTrim(*peers)
	if len(list) > 0 {
		if err := sw.AddPersistentPeers(list); err != nil {
			fatal("persistent peers: %v", err)
		}
	}
	if err := sw.Start(); err != nil {
		fatal("start: %v", err)
	}
	if len(list) > 0 {
		go func() {
			if err := sw.DialPeersAsync(list); err != nil {
				fmt.Printf("dial: %v\n", err)
			}
		}()
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-time.After(*duration):
	case <-sigs:
	}

	_ = sw.Stop()
	r.report()
}

type probe struct {
	p2p.BaseReactor

	want int64

	mtx      sync.Mutex
	seen     map[p2p.ID]string
	asked    bool
	gotBlock int64
	gotBytes int
}

func (r *probe) GetChannels() []*conn.ChannelDescriptor {
	return []*conn.ChannelDescriptor{{
		ID:                  blockchainChannel,
		Priority:            5,
		SendQueueCapacity:   100,
		RecvBufferCapacity:  4096,
		RecvMessageCapacity: 22020096,
	}}
}

func (r *probe) AddPeer(peer p2p.Peer) {
	fmt.Printf("PEER VERBUNDEN: %s  moniker=%q  version=%s\n",
		peer.ID(), peer.NodeInfo().(p2p.DefaultNodeInfo).Moniker, peer.NodeInfo().(p2p.DefaultNodeInfo).Version)

	// tell them we have nothing, then ask what they have
	r.send(peer, &bcproto.Message{Sum: &bcproto.Message_StatusResponse{
		StatusResponse: &bcproto.StatusResponse{Base: 0, Height: 0},
	}})
	r.send(peer, &bcproto.Message{Sum: &bcproto.Message_StatusRequest{
		StatusRequest: &bcproto.StatusRequest{},
	}})
}

func (r *probe) Receive(chID byte, peer p2p.Peer, msgBytes []byte) {
	var msg bcproto.Message
	if err := proto.Unmarshal(msgBytes, &msg); err != nil {
		fmt.Printf("unlesbare nachricht von %s: %v\n", peer.ID(), err)
		return
	}

	switch m := msg.Sum.(type) {
	case *bcproto.Message_StatusResponse:
		r.mtx.Lock()
		r.seen[peer.ID()] = fmt.Sprintf("base=%d height=%d", m.StatusResponse.Base, m.StatusResponse.Height)
		ask := r.want > 0 && !r.asked &&
			m.StatusResponse.Base <= r.want && m.StatusResponse.Height >= r.want
		if ask {
			r.asked = true
		}
		r.mtx.Unlock()

		fmt.Printf("STATUS von %s: base=%d height=%d\n", peer.ID(), m.StatusResponse.Base, m.StatusResponse.Height)
		if ask {
			fmt.Printf("fordere block %d an von %s\n", r.want, peer.ID())
			r.send(peer, &bcproto.Message{Sum: &bcproto.Message_BlockRequest{
				BlockRequest: &bcproto.BlockRequest{Height: r.want},
			}})
		}

	case *bcproto.Message_StatusRequest:
		r.send(peer, &bcproto.Message{Sum: &bcproto.Message_StatusResponse{
			StatusResponse: &bcproto.StatusResponse{Base: 0, Height: 0},
		}})

	case *bcproto.Message_BlockResponse:
		r.mtx.Lock()
		r.gotBlock = m.BlockResponse.Block.Header.Height
		r.gotBytes = m.BlockResponse.Block.Size()
		r.mtx.Unlock()
		fmt.Printf("BLOCK ERHALTEN: höhe=%d txs=%d bytes=%d von %s\n",
			m.BlockResponse.Block.Header.Height,
			len(m.BlockResponse.Block.Data.Txs),
			m.BlockResponse.Block.Size(), peer.ID())

	case *bcproto.Message_NoBlockResponse:
		fmt.Printf("peer %s hat block %d nicht\n", peer.ID(), m.NoBlockResponse.Height)
	}
}

func (r *probe) send(peer p2p.Peer, msg *bcproto.Message) {
	bz, err := proto.Marshal(msg)
	if err != nil {
		fmt.Printf("marshal: %v\n", err)
		return
	}
	peer.Send(blockchainChannel, bz)
}

func (r *probe) report() {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	fmt.Printf("\n===== ERGEBNIS =====\n")
	fmt.Printf("peers, die geantwortet haben: %d\n", len(r.seen))
	for id, s := range r.seen {
		fmt.Printf("  %s  %s\n", id, s)
	}
	if r.gotBlock > 0 {
		fmt.Printf("BLOCK GEHOLT: höhe %d, %d bytes -> 0.34 kann von 0.38-peers syncen\n", r.gotBlock, r.gotBytes)
	} else {
		fmt.Printf("kein block geholt\n")
	}
}

func splitAndTrim(s string) []string {
	var out []string
	for _, p := range splitComma(s) {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitComma(s string) []string {
	var out []string
	cur := ""
	for _, c := range s {
		if c == ',' {
			out = append(out, cur)
			cur = ""
			continue
		}
		if c != ' ' {
			cur += string(c)
		}
	}
	return append(out, cur)
}

func fatal(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "tmprobe: "+format+"\n", args...)
	os.Exit(1)
}
