FROM golang:alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /bookshelf ./cmd/bookshelf

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /bookshelf /bookshelf
ENV PORT=8080 \
    DATA_DIR=/data
EXPOSE 8080
VOLUME ["/data"]
ENTRYPOINT ["/bookshelf"]
