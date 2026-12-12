ALTER TABLE pokestop
    add `images` MEDIUMTEXT default NULL AFTER `url`;

ALTER TABLE gym
    add `images` MEDIUMTEXT default NULL AFTER `url`;
