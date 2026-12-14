# docker build -f tests/e2e/shared/worker/Dockerfile -t worker-controller-e2e-worker:e2e .
FROM golang:1.26 AS builder
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY tests/e2e/shared/worker tests/e2e/shared/worker
RUN CGO_ENABLED=0 go build -o /worker ./tests/e2e/shared/worker

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /worker /worker
USER 65532:65532
ENTRYPOINT ["/worker"]
