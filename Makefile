GO	= go
EXT	=

PLAKAR	= plakar
VERSION	= v0.2.1

# Flags for `plakar pkg add`; plakar >= v1.1.5 needs -allow-unsigned to install
# a package you built yourself
ADDFLAGS	=

all: build

build:
	CGO_ENABLED=0 ${GO} build -trimpath -v -o github-importer${EXT} ./importer

package: build
	rm -f github_${VERSION}_*.ptar
	${PLAKAR} pkg create ./manifest.yaml ${VERSION}

uninstall:
	-${PLAKAR} pkg rm github

install: package
	${PLAKAR} pkg add ${ADDFLAGS} ./github_${VERSION}_*.ptar

reinstall: uninstall install

test:
	${GO} vet ./...
	${GO} test ./...

clean:
	rm -f github-importer${EXT} github_${VERSION}*.ptar

.PHONY: all test build package uninstall install reinstall clean
