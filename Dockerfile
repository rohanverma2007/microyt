FROM golang:1.21-alpine AS builder

WORKDIR /app
COPY main.go .

RUN go mod init yt-converter && \
    go mod tidy && \
    go build -o server main.go

FROM alpine:latest

# Install yt-dlp, ffmpeg, and python3
RUN apk add --no-cache \
    python3 \
    py3-pip \
    ffmpeg \
    ca-certificates

# Install yt-dlp
RUN pip3 install --break-system-packages yt-dlp

WORKDIR /app

# Copy the built binary from builder
COPY --from=builder /app/server .

# Create downloads directory
RUN mkdir -p /app/downloads

EXPOSE 8080

CMD ["./server"]
