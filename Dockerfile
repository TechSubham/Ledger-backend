FROM golang:1.22-alpine AS build
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -o /ai-ledger ./cmd/server

FROM alpine:3.20
COPY --from=build /ai-ledger /ai-ledger
EXPOSE 8080
ENTRYPOINT ["/ai-ledger"]
