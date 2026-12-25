/**
 * The server's own routes for a live channel's logo as its source names it,
 * and for the picture a guide names for a program (docs/tv-api.md, "Channel
 * logos" and "Program images"). Each path names the image; the query only
 * authorizes the read and picks a size.
 */
export const SOURCE_LOGO_PATH = "/api/v2/tv/channel-logos/";
export const PROGRAM_IMAGE_PATH = "/api/v2/tv/program-images/";
