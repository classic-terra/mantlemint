# An era binary of the genesis sync. Build with `make build-static`, which
# passes the wasmvm version go.mod pins.
#
# The Go version tracks what this tree actually builds with; the wasmvm pin does
# not move, because it is part of what makes 2021 blocks execute the way they
# executed in 2021.
# alpine3.17, not later: musl 1.2.4 (alpine 3.18+) dropped the LFS64 symbols
# (fstat64, open64) that the prebuilt libwasmvm_muslc.a of wasmvm 0.16.x links
# against, and the link fails.
FROM golang:1.21-alpine3.17 AS go-builder

# this comes from standard alpine nightly file
#  https://github.com/rust-lang/docker-rust-nightly/blob/master/alpine3.12/Dockerfile
# with some changes to support our toolchain, etc
RUN set -eux; apk add --no-cache ca-certificates build-base;

RUN apk add git build-base cmake linux-headers
# NOTE: add these to run with LEDGER_ENABLED=true
# RUN apk add libusb-dev linux-headers

WORKDIR /code
COPY . /code/

# See https://github.com/CosmWasm/wasmvm/releases. The version is the one
# go.mod pins; the library is checked against the release's checksums.
ARG WASMVM_VERSION
RUN test -n "${WASMVM_VERSION}" || (echo "WASMVM_VERSION is required; build with make build-static" && exit 1)
ADD https://github.com/CosmWasm/wasmvm/releases/download/${WASMVM_VERSION}/libwasmvm_muslc.a /lib/libwasmvm_muslc.a
ADD https://github.com/CosmWasm/wasmvm/releases/download/${WASMVM_VERSION}/checksums.txt /tmp/wasmvm-checksums.txt
RUN grep libwasmvm_muslc.a /tmp/wasmvm-checksums.txt | sed 's#libwasmvm_muslc.a#/lib/libwasmvm_muslc.a#' | sha256sum -c -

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