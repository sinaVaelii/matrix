FROM golang:1.26-alpine AS builder
WORKDIR /app

ARG GOPROXY=https://goproxy.parmincloud.ir,https://proxy.golang.org,direct
ARG GOSUMDB=off

ENV GOPROXY=${GOPROXY} \
    GOSUMDB=${GOSUMDB} \
    CGO_ENABLED=0

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go build -o server .

FROM alpine:latest
WORKDIR /root/
RUN apk --no-cache add ca-certificates tzdata && mkdir -p /root/data
COPY --from=builder /app/server .
ENV DB_PATH=/root/data/focus_matrix.db \
    TZ=Asia/Tehran
EXPOSE 8080
CMD ["./server"]
