DIST_DIR := dist
PKG := ./cmd/partition-manual
WINDOWS_BIN := $(DIST_DIR)/PartitionManual.exe
LINUX_BIN := $(DIST_DIR)/partition-manual

.PHONY: test test-race vet build-windows build-linux verify-all clean

test:
	go test -v ./...

test-race:
	go test -race -count=1 ./...

vet:
	go vet ./...
	GOOS=windows GOARCH=amd64 go vet ./...

build-windows:
	@mkdir -p $(DIST_DIR)
	GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(WINDOWS_BIN) $(PKG)
	@echo "Compilado: $(WINDOWS_BIN)"
	@echo "Nota: opcionalmente embuta cmd/partition-manual/app.manifest via windres/rsrc (.syso) antes do build."

build-linux:
	@mkdir -p $(DIST_DIR)
	GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(LINUX_BIN) $(PKG)
	@echo "Compilado: $(LINUX_BIN)"

verify-all: vet test-race build-windows build-linux
	@echo "Verificação completa: vet, test-race e builds (Windows/Linux) OK."

clean:
	rm -rf $(DIST_DIR)
