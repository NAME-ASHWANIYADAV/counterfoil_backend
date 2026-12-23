# Counterfoil backend: one image for any container host (Railway, Fly, etc.).
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/cfoil ./cmd/cfoil

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 1000 app
WORKDIR /app
# The demo reads extensions/, policy/, rules/, integrations/ and the web
# templates from the repo root at runtime.
COPY --from=build /src /app
COPY --from=build /out/cfoil /app/cfoil
RUN rm -rf /app/.git /app/data && mkdir -p /app/data && chown -R app:app /app
USER app
ENV PORT=8080 CFOIL_TRUSTED_PROXY=1 TZ=Asia/Kolkata
EXPOSE 8080
CMD ["/app/cfoil", "demo"]
