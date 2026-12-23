import os,time
i=0
while True:
    p='/root/h/w/mnt/bg%d'%i
    try:
        f=os.open(p,os.O_RDWR|os.O_CREAT)
        for k in range(10**7):
            for j in range(4): os.pwrite(f,b'z'*65536,((k*4+j)%128)*65536)
            time.sleep(.025)
    except OSError: i=(i+1)%50; time.sleep(.1)
