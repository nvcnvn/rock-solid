# warm.py DIR: writes ~20 MB/s until killed, so that the node asks for and holds a space grant
import os, sys, time
fd = os.open(sys.argv[1]+f'/warm{os.getpid()}', os.O_RDWR|os.O_CREAT); b = b'w'*65536; i = 0
while True:
    try:
        os.pwrite(fd, b, (i % 512)*65536)
        if i % 64 == 63: os.fdatasync(fd)
    except OSError: 
        try: fd = os.open(sys.argv[1]+f'/warm{os.getpid()}', os.O_RDWR|os.O_CREAT)
        except OSError: pass
    i += 1; time.sleep(.003)
