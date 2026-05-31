FROM golang:1.25-alpine AS builder

WORKDIR /app

RUN apk add --no-cache git

# Build context expects to be the apis/ umbrella so the local replace
# directive (../plate-auth) resolves correctly when we wire user-JWT auth
# in Phase 3. For Phase 1 we don't import plate-auth-common, but the build
# layout already accommodates it.

COPY plate-auth/ ./plate-auth/

COPY cost-api/go.mod cost-api/go.sum ./cost-api/
WORKDIR /app/cost-api
RUN go mod download

COPY cost-api/ .

RUN CGO_ENABLED=0 GOOS=linux go build -o cost-api .

# ----------------------------------------------------------------------------
FROM alpine:3.19

WORKDIR /app

RUN apk --no-cache add ca-certificates

COPY --from=builder /app/cost-api/cost-api .
COPY --from=builder /app/cost-api/config.yaml .

EXPOSE 8090

CMD ["./cost-api", "serve"]
