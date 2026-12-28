# Run lint and test.
default: check

# Run all tests.
test:
    blood test

# Write the answers in the transcripts of testdata anew.
record:
    RECORD=1 blood test -k transcripts

# Run the prek hooks: file checks, the Blood checker and tests.
check:
    prek run --all-files

# Build the cells binary and install it.
install:
    mkdir -p build ~/.local/bin
    blood build --release -o build/cells
    install build/cells ~/.local/bin/cells
