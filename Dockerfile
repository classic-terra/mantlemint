# An era binary of the genesis sync. Build with `make build-static`, which
# passes the wasmvm version go.mod pins.
#
# The Go version tracks what this tree actually builds with; the wasmvm pin does
# not move, because it is part of what makes 2021 blocks execute the way they
# executed in 2021.
# The builder is the one terra core v0.5.5-oracle's own release was built with
# (golang:1.16-alpine3.12): the Go toolchain is part of what decides how
# blocks execute -- Go 1.19 changed sort.Sort, which the oracle's tally depends
# on before height 5,701,000 -- so this era is built with the era's toolchain.
FROM golang:1.16-alpine3.12 AS go-builder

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
RUN git clone --depth 1 --branch v2.0.9 https://github.com/microsoft/mimalloc; cd mimalloc; mkdir build; cd build; cmake ..; make -j$(nproc); make install

# force it to use static lib (from above) not standard libgo_cosmwasm.so file.
# -z muldefs: libwasmvm_muslc.a of wasmvm 0.16.x carries musl objects of its
# own, which collide with libc.a in a fully static link. terra linked against
# musl dynamically and never met this; a static binary has to allow it.
# Stamped in rather than derived at runtime: this binary is carried to a
# machine with no checkout, and "which mantlemint is this" has to be answerable
# from the log of a process that has been running for weeks.
ARG GIT_VERSION=dev
ARG GIT_COMMIT=unknown

RUN LEDGER_ENABLED=false go build -work -tags muslc,linux -mod=readonly \
    -ldflags="-X main.Version=${GIT_VERSION} -X main.Commit=${GIT_COMMIT} -extldflags '-L/code/mimalloc/build -lmimalloc -Wl,-z,muldefs -static'" \
    -o build/mantlemint .

FROM alpine:3.12

WORKDIR /root

COPY --from=go-builder /code/build/mantlemint /usr/local/bin/mantlemint

# rest server
EXPOSE 1317
# grpc
EXPOSE 9090

CMD ["/usr/local/bin/mantlemint"]