#!/bin/bash
# The 6.12 batch, after booting 6.12.122-ws4: the reproducer per variant.
cd ~/k
./variants.sh 30 stock 612-k185 612-w1 612-w2t 612-w1t 612-final2
echo batch-done
