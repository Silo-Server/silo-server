import { stem } from "./words";

/**
 * Words people use for the same thing. Each line is one meaning; its first word
 * is only a name for it. Search treats them as nearly equal wherever they
 * appear, so one phrase or label covers them all. English only.
 *
 * Add a word only when it means this in nearly every setting: "play" is not
 * "stream", and "show" is both a series and a verb.
 */
const MEANINGS = `
movie film flick
series tvshow
episode ep
person user people someone somebody anyone guy member
relative family mom mum mother dad father wife husband spouse partner grandma grandpa brother sister cousin aunt uncle roommate relative
friend buddy mate neighbor
horror scary violent violence gory gore
child kid son daughter toddler teen teenager children
buffer stutter lag freeze choppy laggy stall jerky hang pause
slow sluggish
fast quick speed faster
picture image photo artwork
poster cover thumbnail
video footage
subtitle caption cc sub srt closedcaption
dub dubbed
sound audio volume voice
language tongue
big large bigger larger huge
small tiny smaller little
bright brightness glare
color colour
quality resolution
4k uhd 2160p
1080p fullhd
gpu graphicscard videocard nvidia amd intel nvenc quicksync qsv vaapi
cpu processor
transcode convert encode reencode
password passcode passphrase
login signin logon log
logout signout
signup register registration
invite invitation
remove delete erase wipe clear
hide conceal
block restrict forbid prevent ban
allow enable permit
disable off
setting option preference
limit cap restrict maximum max quota
notification alert notify ping
email mail newsletter
phone mobile iphone android smartphone cell
tv television telly
computer pc laptop desktop
browser chrome firefox safari
server box machine
internet web online wifi connection network
remote away outside
folder directory path
disk drive storage harddrive space
restore recover
library collection
schedule cron nightly
log journal
error crash broken fail failure bug
fix repair
update upgrade refresh
intro opening
credits outro ending
skip jump
next following
continue resume
watched seen finished
unwatched unseen
history past
rating score review
recommend suggest suggestion recommendation
homepage home frontpage
theme appearance look
font text letter writing
download offline
request ask
approve accept
plugin addon extension
import migrate transfer
sync synchronize
`;

const meanings = new Map<string, string>();
for (const line of MEANINGS.trim().split("\n")) {
  const [name, ...words] = line.split(" ");
  for (const word of [name!, ...words]) {
    if (!meanings.has(stem(word))) meanings.set(stem(word), stem(name!));
  }
}

/** The meaning a stemmed word stands for, or the word itself. */
export function meaningOf(word: string): string {
  return meanings.get(word) ?? word;
}
