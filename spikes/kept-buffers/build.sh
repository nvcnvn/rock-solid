#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
go build -o bin/kept .
