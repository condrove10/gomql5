#!/usr/bin/env perl
# One set of redaction rules for session output and archived evidence. Values
# come only from the caller's configured secret/proxy variables, never argv.
use strict;
use warnings;
use File::Find ();

my @values;
sub decode_uri {
    my ($s) = @_;
    $s =~ s/%([0-9a-f]{2})/chr(hex($1))/egi;
    return $s;
}
sub encode_uri {
    my ($s) = @_;
    $s =~ s/([^A-Za-z0-9_.~-])/sprintf('%%%02X', ord($1))/eg;
    return $s;
}
for my $name (split / /, $ENV{SECRET_VAR_LIST} // '') {
    my $value = $ENV{$name} // '';
    push @values, $value if length($value) >= 3;
    next unless $name =~ /\A(?:https?|all)_proxy\z/i;
    # Proxy syntax permits an optional scheme. Split before percent-decoding:
    # an escaped colon belongs to a username/password, not the separator.
    next unless $value =~ m{\A(?:[A-Za-z][A-Za-z0-9+.-]*://)?([^/?#]+)@};
    my $userinfo = $1;
    my ($user, $password) = split /:/, $userinfo, 2;
    for my $part ($userinfo, $user, $password) {
        next unless defined($part) && length($part);
        my $decoded = decode_uri($part);
        push @values, $part, $decoded, encode_uri($decoded);
    }
}
my %seen;
my @patterns = map {
    # Percent escapes are case-insensitive, while the credential bytes retain
    # their case. This covers raw, decoded, and re-escaped tool diagnostics.
    join '', map {
        if (/\A%([0-9a-f])([0-9a-f])\z/i) {
            my ($first, $second) = ($1, $2);
            '%' . join('', map { /[a-f]/i ? '[' . uc($_) . lc($_) . ']' : $_ } ($first, $second));
        } else { quotemeta($_) }
    } split /(%[0-9a-f]{2})/i, $_;
} sort { length($b) <=> length($a) } grep { length($_) && !$seen{$_}++ } @values;
my $pattern = @patterns ? qr/@{[join '|', @patterns]}/ : undef;
sub redact {
    my ($text) = @_;
    $text =~ s/$pattern/[REDACTED]/g if defined $pattern;
    return $text;
}

if (@ARGV) {
    die "usage: session-redact.pl [--scan DIRECTORY]\n" unless @ARGV == 2 && $ARGV[0] eq '--scan' && -d $ARGV[1];
    my $found = 0;
    File::Find::find({ no_chdir => 1, wanted => sub {
        return unless -f $_ && !-l $_;
        open my $in, '<:raw', $_ or die "cannot read evidence file\n";
        local $/;
        my $original = <$in> // '';
        close $in or die "cannot close evidence file\n";
        my $redacted = redact($original);
        return if $original eq $redacted;
        # Replacing arbitrary bytes corrupts screenshots, executables and other
        # binary evidence. Refuse the bundle when such a file matches.
        die "credential matched binary evidence; refusing to bundle $_\n" if index($original, "\0") >= 0;
        open my $out, '>:raw', $_ or die "cannot redact evidence file\n";
        print {$out} $redacted or die "cannot write redacted evidence\n";
        close $out or die "cannot close redacted evidence\n";
        print "WARNING: credential value found in: $_ (redacting)\n";
        $found = 1;
    }}, $ARGV[1]);
    exit($found ? 1 : 0);
}
$| = 1;
while (my $line = <STDIN>) { print redact($line); }
