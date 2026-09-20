# The era-1 binary of the genesis sync: terra core v0.5.x, tendermint 0.34,
# cosmos-sdk 0.44. Build with `make build-static`.
#
# The Go version tracks what this tree actually builds with; the wasmvm pin does
# not move, because it is part of what makes 2021 blocks execute the way they
# executed in 2021.
FROM golang:1.21-alpine3.19 AS go-builder

# this comes from standard alpine nightly file
#  https://github.com/rust-lang/docker-rust-nightly/blob/master/alpine3.12/Dockerfile
# with some changes to support our toolchain, etc
RUN set -eux; apk add --no-cache ca-certificates build-base;

RUN apk add git build-base cmake linux-headers
# NOTE: add these to run with LEDGER_ENABLED=true
# RUN apk add libusb-dev linux-headers

WORKDIR /code
COPY . /code/

# See https://github.com/CosmWasm/wasmvm/releases
ADD https://github.com/cosmwasm/wasmvm/releases/download/v0.16.6/libwasmvm_muslc.x86_64.a /lib/libwasmvm_muslc.a

# use mimalloc for musl
RUN git clone --depth 1 https://github.com/microsoft/mimalloc; cd mimalloc; mkdir build; cd build; cmake ..; make -j$(nproc); make install

# force it to use static lib (from above) not standard libgo_cosmwasm.so file
# Stamped in rather than derived at runtime: this binary is carried to a
# machine with no checkout, and "which mantlemint is this" has to be answerable
# from the log of a process that has been running for weeks.
ARG GIT_VERSION=dev
ARG GIT_COMMIT=unknown

RUN LEDGER_ENABLED=false go build -work -tags muslc,linux -mod=readonly \
    -ldflags="-X main.Version=${GIT_VERSION} -X main.Commit=${GIT_COMMIT} -extldflags '-L/code/mimalloc/build -lmimalloc -static'" \
    -o build/mantlemint .

FROM alpine:3.12

WORKDIR /root

COPY --from=go-builder /code/build/mantlemint /usr/local/bin/mantlemint

# rest server
EXPOSE 1317
# grpc
EXPOSE 9090

CMD ["/usr/local/bin/mantlemint"]