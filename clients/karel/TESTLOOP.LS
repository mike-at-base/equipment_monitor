/PROG  TESTLOOP
/ATTR
OWNER		= MNEDITOR;
COMMENT		= "EMHub line trace test";
PROG_SIZE	= 0;
CREATE		= DATE 26-08-19  TIME 08:30:00;
MODIFIED	= DATE 26-08-19  TIME 08:30:00;
FILE_NAME	= ;
VERSION		= 0;
LINE_COUNT	= 44;
MEMORY_SIZE	= 0;
PROTECT		= READ_WRITE;
TCD:  STACK_SIZE	= 0,
      TASK_PRIORITY	= 50,
      TIME_SLICE	= 0,
      BUSY_LAMP_OFF	= 0,
      ABORT_REQUEST	= 0,
      PAUSE_REQUEST	= 0;
DEFAULT_GROUP	= *,*,*,*,*;
CONTROL_CODE	= 00000000 00000000;
LOCAL_REGISTERS	= 0,0,0;
/MN
   1:  !EMHub line-tracking test ;
   2:  !NO MOTION - safe in any mode ;
   3:  !R[95]=loop  R[96]=last line ;
   4:  R[95]=0 ;
   5:  R[96]=0 ;
   6:  LBL[1] ;
   7:  R[96]=7 ;
   8:  R[96]=8 ;
   9:  R[96]=9 ;
  10:  R[96]=10 ;
  11:  R[96]=11 ;
  12:  R[96]=12 ;
  13:  R[96]=13 ;
  14:  R[96]=14 ;
  15:  R[96]=15 ;
  16:  R[96]=16 ;
  17:  R[96]=17 ;
  18:  R[96]=18 ;
  19:  R[96]=19 ;
  20:  R[96]=20 ;
  21:  R[96]=21 ;
  22:  R[96]=22 ;
  23:  R[96]=23 ;
  24:  R[96]=24 ;
  25:  R[96]=25 ;
  26:  R[96]=26 ;
  27:  R[96]=27 ;
  28:  R[96]=28 ;
  29:  R[96]=29 ;
  30:  R[96]=30 ;
  31:  R[96]=31 ;
  32:  R[96]=32 ;
  33:  R[96]=33 ;
  34:  R[96]=34 ;
  35:  R[96]=35 ;
  36:  R[96]=36 ;
  37:  R[96]=37 ;
  38:  R[96]=38 ;
  39:  R[96]=39 ;
  40:  R[96]=40 ;
  41:  R[96]=41 ;
  42:  R[96]=42 ;
  43:  R[95]=R[95]+1 ;
  44:  JMP LBL[1] ;
/POS
/END
